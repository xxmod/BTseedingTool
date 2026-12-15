package transmission

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ManagedConfig configures a btseeder-supervised local transmission-daemon process.
type ManagedConfig struct {
	Binary       string
	ConfigDir    string
	DownloadDir  string
	RPCPort      int // 0 = pick a free loopback port automatically
	BTListenPort int
	GlobalPTMode bool
}

// Daemon supervises a local transmission-daemon child process.
type Daemon struct {
	cfg      ManagedConfig
	binPath  string
	rpcPort  int
	rpcUser  string
	rpcPass  string
	rpcURL   string
	client   *Client
	onReady  func()

	mu      sync.Mutex
	cmd     *exec.Cmd
	stopped bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// StartManaged resolves the transmission-daemon binary, writes an isolated loopback-only settings.json,
// launches the daemon in foreground mode, and waits until RPC becomes responsive.
func StartManaged(cfg ManagedConfig, onRestart func()) (*Daemon, error) {
	bin := strings.TrimSpace(cfg.Binary)
	if bin == "" {
		bin = "transmission-daemon"
	}
	binPath, err := exec.LookPath(bin)
	if err != nil {
		return nil, fmt.Errorf("未找到 %q 可执行文件（请先安装 Transmission，例如 Debian/Ubuntu: apt install transmission-daemon，Alpine: apk add transmission-daemon；或在配置中切换为外接 RPC 模式）: %w", bin, err)
	}
	if err := os.MkdirAll(cfg.ConfigDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建 Transmission 配置目录失败: %w", err)
	}
	if err := os.MkdirAll(cfg.DownloadDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建下载目录失败: %w", err)
	}

	rpcPort := cfg.RPCPort
	if rpcPort <= 0 {
		p, err := pickFreePort()
		if err != nil {
			return nil, fmt.Errorf("分配本地 Transmission RPC 端口失败: %w", err)
		}
		rpcPort = p
	}

	rpcUser := "btseeder"
	rpcPass := randomToken(20)
	rpcURL := fmt.Sprintf("http://127.0.0.1:%d/transmission/rpc", rpcPort)

	if err := writeManagedSettings(cfg, rpcPort, rpcUser, rpcPass); err != nil {
		return nil, fmt.Errorf("写入 Transmission settings.json 失败: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	d := &Daemon{
		cfg:     cfg,
		binPath: binPath,
		rpcPort: rpcPort,
		rpcUser: rpcUser,
		rpcPass: rpcPass,
		rpcURL:  rpcURL,
		client:  NewClient(rpcURL, rpcUser, rpcPass),
		onReady: onRestart,
		ctx:     ctx,
		cancel:  cancel,
	}

	exitCh, err := d.launchChild()
	if err != nil {
		cancel()
		return nil, err
	}

	if err := d.waitReady(exitCh, 15*time.Second); err != nil {
		d.Stop()
		return nil, err
	}

	// Supervise child process for automatic recovery if transmission-daemon crashes.
	d.wg.Add(1)
	go d.supervise(exitCh)
	return d, nil
}

// Client returns the authenticated RPC client pointing at this managed daemon.
func (d *Daemon) Client() *Client {
	return d.client
}

// RPCURL returns the loopback RPC URL of the managed daemon.
func (d *Daemon) RPCURL() string {
	return d.rpcURL
}

// Stop terminates the managed transmission-daemon cleanly.
func (d *Daemon) Stop() {
	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		return
	}
	d.stopped = true
	cmd := d.cmd
	d.mu.Unlock()

	d.cancel()
	if cmd != nil && cmd.Process != nil {
		terminateProcess(cmd.Process)
	}

	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		d.mu.Lock()
		c := d.cmd
		d.mu.Unlock()
		if c != nil && c.Process != nil {
			_ = c.Process.Kill()
		}
	}
}

func (d *Daemon) launchChild() (chan error, error) {
	logPath := filepath.Join(d.cfg.ConfigDir, "transmission.log")
	args := []string{
		"--foreground",
		"--config-dir", d.cfg.ConfigDir,
		"--logfile", logPath,
	}
	cmd := exec.Command(d.binPath, args...)
	cmd.Dir = d.cfg.ConfigDir
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 transmission-daemon 失败: %w", err)
	}

	d.mu.Lock()
	d.cmd = cmd
	d.mu.Unlock()

	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
	}()
	return exitCh, nil
}

func (d *Daemon) waitReady(exitCh <-chan error, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case err := <-exitCh:
			if err == nil {
				return errors.New("transmission-daemon 启动后立即退出")
			}
			return fmt.Errorf("transmission-daemon 启动失败并退出: %w", err)
		default:
		}

		reqCtx, cancel := context.WithTimeout(d.ctx, 1500*time.Millisecond)
		_, err := d.client.SessionGet(reqCtx)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("等待 transmission-daemon RPC 就绪超时 (%s): %w", d.rpcURL, lastErr)
}

func (d *Daemon) supervise(exitCh chan error) {
	defer d.wg.Done()
	for {
		select {
		case <-d.ctx.Done():
			// Wait briefly for child to exit after Stop() signaled it.
			select {
			case <-exitCh:
			case <-time.After(4 * time.Second):
			}
			return
		case err := <-exitCh:
			d.mu.Lock()
			stopped := d.stopped
			d.mu.Unlock()
			if stopped || d.ctx.Err() != nil {
				return
			}
			slog.Warn("managed transmission-daemon exited unexpectedly, restarting", "err", err)
			select {
			case <-d.ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			nextCh, startErr := d.launchChild()
			if startErr != nil {
				slog.Error("failed to restart transmission-daemon", "err", startErr)
				select {
				case <-d.ctx.Done():
					return
				case <-time.After(5 * time.Second):
				}
				continue
			}
			exitCh = nextCh
			if readyErr := d.waitReady(exitCh, 15*time.Second); readyErr != nil {
				slog.Error("restarted transmission-daemon failed readiness check", "err", readyErr)
				continue
			}
			slog.Info("managed transmission-daemon restarted successfully", "rpc", d.rpcURL)
			if d.onReady != nil {
				d.onReady()
			}
		}
	}
}

func writeManagedSettings(cfg ManagedConfig, rpcPort int, user, pass string) error {
	settingsPath := filepath.Join(cfg.ConfigDir, "settings.json")
	settings := map[string]any{}
	if existing, err := os.ReadFile(settingsPath); err == nil {
		_ = json.Unmarshal(existing, &settings)
	}

	// Enforce loopback-only authenticated RPC and btseeder-managed baseline.
	settings["download-dir"] = cfg.DownloadDir
	settings["incomplete-dir-enabled"] = false
	settings["peer-port"] = cfg.BTListenPort
	settings["peer-port-random-on-start"] = false
	settings["port-forwarding-enabled"] = false
	settings["rpc-enabled"] = true
	settings["rpc-bind-address"] = "127.0.0.1"
	settings["rpc-port"] = rpcPort
	settings["rpc-url"] = "/transmission/"
	settings["rpc-authentication-required"] = true
	settings["rpc-username"] = user
	settings["rpc-password"] = pass // Transmission automatically hashes plaintext passwords on startup.
	settings["rpc-whitelist-enabled"] = true
	settings["rpc-whitelist"] = "127.0.0.1,::1"
	settings["rpc-host-whitelist-enabled"] = false
	settings["dht-enabled"] = !cfg.GlobalPTMode
	settings["pex-enabled"] = !cfg.GlobalPTMode
	settings["lpd-enabled"] = false
	settings["utp-enabled"] = true
	settings["encryption"] = 1 // prefer encrypted peers
	settings["ratio-limit-enabled"] = false
	settings["idle-seeding-limit-enabled"] = false
	settings["trash-original-torrent-files"] = false
	settings["start-added-torrents"] = true
	settings["rename-partial-files"] = false
	settings["umask"] = 18 // 0022

	raw, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	tmp := settingsPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, settingsPath)
}

func pickFreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0, errors.New("unexpected listener address")
	}
	return addr.Port, nil
}

func randomToken(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func terminateProcess(p *os.Process) {
	if runtime.GOOS == "windows" {
		_ = p.Kill()
		return
	}
	_ = p.Signal(os.Interrupt)
}
