package engine

import (
	"fmt"
	"strings"
)

var azureusClients = map[string]string{
	"qB": "qBittorrent",
	"TR": "Transmission",
	"UT": "uTorrent",
	"UM": "uTorrent Mac",
	"UW": "uTorrent Web",
	"DE": "Deluge",
	"LT": "libtorrent",
	"lt": "libTorrent (rTorrent)",
	"AZ": "Vuze/Azureus",
	"BT": "BitTorrent",
	"BC": "BitComet",
	"XL": "Xunlei",
	"SD": "Thunder",
	"FD": "Free Download Manager",
	"AR": "Aria2",
	"GT": "GoTorrent",
	"AT": "Artemis",
	"BI": "BiglyBT",
	"PI": "PicoTorrent",
	"KT": "KTorrent",
	"WT": "WebTorrent",
	"WW": "WebTorrent",
	"FG": "FlashGet",
	"MO": "MonoTorrent",
	"RN": "Rain",
	"TB": "Torch",
	"TIX": "Tixati",
}

// ParsePeerClient returns a human-readable client name from the extended handshake or BEP 20 peer ID.
func ParsePeerClient(extName string, peerID [20]byte) string {
	extName = strings.TrimSpace(extName)
	if extName != "" {
		return sanitizeASCII(extName, 48)
	}
	raw := string(peerID[:])
	// Azureus-style: -XX1234-...
	if len(raw) >= 8 && raw[0] == '-' && raw[7] == '-' {
		code := raw[1:3]
		ver := formatAzureusVersion(raw[3:7])
		if name, ok := azureusClients[code]; ok {
			if ver != "" {
				return fmt.Sprintf("%s %s", name, ver)
			}
			return name
		}
		if isPrintableASCII(code) {
			return fmt.Sprintf("%s %s", code, ver)
		}
	}
	// anacrolix/torrent default prefix "-GT..." or similar.
	if strings.HasPrefix(raw, "-GT") {
		return "anacrolix/torrent"
	}
	if strings.HasPrefix(raw, "M") && len(raw) >= 8 && raw[2] == '-' {
		return "BitTorrent Mainline"
	}
	if strings.HasPrefix(raw, "exbc") || strings.HasPrefix(raw, "FUTB") {
		return "BitComet"
	}
	if strings.HasPrefix(raw, "TIX") {
		return "Tixati"
	}
	return "Unknown"
}

func formatAzureusVersion(v string) string {
	var parts []string
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c >= '0' && c <= '9' {
			parts = append(parts, string(c))
		} else if c >= 'A' && c <= 'Z' {
			parts = append(parts, fmt.Sprintf("%d", int(c-'A')+10))
		}
	}
	for len(parts) > 2 && parts[len(parts)-1] == "0" {
		parts = parts[:len(parts)-1]
	}
	return strings.Join(parts, ".")
}

func isPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func sanitizeASCII(s string, maxLen int) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 0x20 && r <= 0x7e {
			b.WriteRune(r)
			if b.Len() >= maxLen {
				break
			}
		}
	}
	res := strings.TrimSpace(b.String())
	if res == "" {
		return "Unknown"
	}
	return res
}
