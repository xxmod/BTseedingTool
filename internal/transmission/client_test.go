package transmission

import (
	"context"
	"fmt"
	"testing"
)

func buildSampleTorrent(name string, length int64, private bool, announce string) []byte {
	priv := ""
	if private {
		priv = "7:privatei1e"
	}
	pieces := "12345678901234567890"
	info := fmt.Sprintf("d6:lengthi%de4:name%d:%s12:piece lengthi16384e6:pieces20:%s%se",
		length, len(name), name, pieces, priv)
	return []byte(fmt.Sprintf("d8:announce%d:%s4:info%se", len(announce), announce, info))
}

func TestParseTorrentMeta(t *testing.T) {
	rawPub := buildSampleTorrent("ubuntu.iso", 1048576, false, "http://tracker.public/announce")
	meta, err := ParseTorrentMeta(rawPub)
	if err != nil {
		t.Fatalf("ParseTorrentMeta public failed: %v", err)
	}
	if len(meta.InfoHash) != 40 || meta.Name != "ubuntu.iso" || meta.TotalSize != 1048576 || meta.Private {
		t.Fatalf("unexpected public meta: %+v", meta)
	}

	rawPriv := buildSampleTorrent("pt-pack", 2097152, true, "https://pt.example.org/announce?passkey=abc")
	metaPriv, err := ParseTorrentMeta(rawPriv)
	if err != nil {
		t.Fatalf("ParseTorrentMeta private failed: %v", err)
	}
	if !metaPriv.Private || metaPriv.TotalSize != 2097152 || metaPriv.Name != "pt-pack" {
		t.Fatalf("unexpected private meta: %+v", metaPriv)
	}
}

func TestClientSessionAndTrackerInjection(t *testing.T) {
	mock := NewMockServer(t.TempDir())
	defer mock.Close()

	cl := NewClient(mock.RPCURL(), "", "")
	ctx := context.Background()

	sess, err := cl.SessionGet(ctx)
	if err != nil {
		t.Fatalf("SessionGet failed: %v", err)
	}
	if sess.RPCVersion != 17 || !sess.DHTEnabled {
		t.Fatalf("unexpected session: %+v", sess)
	}

	// Toggle PT mode via session-set.
	if err := cl.SessionSet(ctx, map[string]any{
		"dht-enabled": false,
		"pex-enabled": false,
		"lpd-enabled": false,
	}); err != nil {
		t.Fatalf("SessionSet failed: %v", err)
	}
	if mock.Session().DHTEnabled || mock.Session().PEXEnabled {
		t.Fatalf("expected DHT/PEX disabled, got %+v", mock.Session())
	}

	raw := buildSampleTorrent("demo.bin", 65536, false, "http://orig.tracker/announce")
	added, err := cl.TorrentAdd(ctx, raw, "", t.TempDir(), false)
	if err != nil || added.Duplicate {
		t.Fatalf("TorrentAdd failed: %+v err=%v", added, err)
	}

	list, err := cl.TorrentGet(ctx, []any{added.ID}, nil)
	if err != nil || len(list) != 1 {
		t.Fatalf("TorrentGet failed: len=%d err=%v", len(list), err)
	}

	if err := cl.TorrentAddTrackers(ctx, added.ID, list[0].Trackers, []string{
		"udp://tracker.opentrackr.org:1337/announce",
		"http://orig.tracker/announce", // duplicate must be ignored
	}); err != nil {
		t.Fatalf("TorrentAddTrackers failed: %v", err)
	}

	got, ok := mock.TorrentByHash(added.HashString)
	if !ok || len(got.Trackers) != 2 {
		t.Fatalf("expected 2 unique trackers after injection, got ok=%v trackers=%+v", ok, got.Trackers)
	}
}
