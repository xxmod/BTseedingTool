package transmission

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// TorrentMeta holds lightweight metadata extracted directly from raw .torrent bencode bytes.
type TorrentMeta struct {
	InfoHash  string
	Name      string
	TotalSize int64
	Private   bool
}

// ParseTorrentMeta parses a .torrent file without external dependencies to extract
// its infohash, display name, total size, and BEP 27 private flag.
func ParseTorrentMeta(raw []byte) (TorrentMeta, error) {
	if len(raw) == 0 {
		return TorrentMeta{}, errors.New("种子文件为空")
	}
	p := &bencodeParser{data: raw}
	top, err := p.parseDict()
	if err != nil {
		return TorrentMeta{}, fmt.Errorf("解析 .torrent 失败: %w", err)
	}
	infoItem, ok := top["info"]
	if !ok || infoItem.kind != bDict {
		return TorrentMeta{}, errors.New("无效的 .torrent 文件：缺少 info 字典")
	}

	infoBytes := raw[infoItem.rawStart:infoItem.rawEnd]
	infoDict := infoItem.dict

	var meta TorrentMeta
	// Determine v1 vs v2-only infohash.
	// Hybrid torrents have "pieces" (v1) and "file tree" (v2) -> v1 SHA-1 infohash is canonical for Transmission.
	// Pure v2 torrents have "meta version" == 2 and no "pieces" -> truncated SHA-256 (first 20 bytes) per BEP 52.
	_, hasPieces := infoDict["pieces"]
	if mv, ok := infoDict["meta version"]; ok && mv.kind == bInt && mv.intVal == 2 && !hasPieces {
		sum := sha256.Sum256(infoBytes)
		meta.InfoHash = hex.EncodeToString(sum[:20])
	} else {
		sum := sha1.Sum(infoBytes)
		meta.InfoHash = hex.EncodeToString(sum[:])
	}

	if v, ok := infoDict["name.utf-8"]; ok && v.kind == bBytes && len(v.bytesVal) > 0 {
		meta.Name = string(v.bytesVal)
	} else if v, ok := infoDict["name"]; ok && v.kind == bBytes && len(v.bytesVal) > 0 {
		meta.Name = string(v.bytesVal)
	}
	meta.Name = strings.TrimSpace(meta.Name)

	if v, ok := infoDict["private"]; ok && v.kind == bInt && v.intVal == 1 {
		meta.Private = true
	}

	if v, ok := infoDict["length"]; ok && v.kind == bInt && v.intVal > 0 {
		meta.TotalSize = v.intVal
	} else if files, ok := infoDict["files"]; ok && files.kind == bList {
		var total int64
		for _, f := range files.list {
			if f.kind == bDict {
				if l, ok := f.dict["length"]; ok && l.kind == bInt && l.intVal > 0 {
					total += l.intVal
				}
			}
		}
		meta.TotalSize = total
	} else if ft, ok := infoDict["file tree"]; ok && ft.kind == bDict {
		meta.TotalSize = sumFileTree(ft.dict)
	}

	return meta, nil
}

func sumFileTree(node map[string]bValue) int64 {
	var total int64
	for k, v := range node {
		if v.kind != bDict {
			continue
		}
		if k == "" {
			if l, ok := v.dict["length"]; ok && l.kind == bInt && l.intVal > 0 {
				total += l.intVal
			}
			continue
		}
		total += sumFileTree(v.dict)
	}
	return total
}

type bKind uint8

const (
	bBytes bKind = iota + 1
	bInt
	bList
	bDict
)

type bValue struct {
	kind     bKind
	bytesVal []byte
	intVal   int64
	list     []bValue
	dict     map[string]bValue
	rawStart int
	rawEnd   int
}

type bencodeParser struct {
	data []byte
	pos  int
}

func (p *bencodeParser) parseValue() (bValue, error) {
	if p.pos >= len(p.data) {
		return bValue{}, errors.New("unexpected EOF")
	}
	start := p.pos
	switch p.data[p.pos] {
	case 'i':
		v, err := p.parseInt()
		if err != nil {
			return bValue{}, err
		}
		return bValue{kind: bInt, intVal: v, rawStart: start, rawEnd: p.pos}, nil
	case 'l':
		list, err := p.parseList()
		if err != nil {
			return bValue{}, err
		}
		return bValue{kind: bList, list: list, rawStart: start, rawEnd: p.pos}, nil
	case 'd':
		dict, err := p.parseDict()
		if err != nil {
			return bValue{}, err
		}
		return bValue{kind: bDict, dict: dict, rawStart: start, rawEnd: p.pos}, nil
	default:
		b, err := p.parseBytes()
		if err != nil {
			return bValue{}, err
		}
		return bValue{kind: bBytes, bytesVal: b, rawStart: start, rawEnd: p.pos}, nil
	}
}

func (p *bencodeParser) parseInt() (int64, error) {
	if p.pos >= len(p.data) || p.data[p.pos] != 'i' {
		return 0, errors.New("expected 'i'")
	}
	p.pos++
	end := bytes.IndexByte(p.data[p.pos:], 'e')
	if end < 0 {
		return 0, errors.New("unterminated integer")
	}
	numStr := string(p.data[p.pos : p.pos+end])
	p.pos += end + 1
	v, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid integer %q: %w", numStr, err)
	}
	return v, nil
}

func (p *bencodeParser) parseBytes() ([]byte, error) {
	colon := bytes.IndexByte(p.data[p.pos:], ':')
	if colon <= 0 {
		return nil, errors.New("invalid byte string length")
	}
	n, err := strconv.Atoi(string(p.data[p.pos : p.pos+colon]))
	if err != nil || n < 0 {
		return nil, errors.New("negative or invalid byte string length")
	}
	p.pos += colon + 1
	if p.pos+n > len(p.data) {
		return nil, errors.New("byte string exceeds input")
	}
	out := p.data[p.pos : p.pos+n]
	p.pos += n
	return out, nil
}

func (p *bencodeParser) parseList() ([]bValue, error) {
	if p.pos >= len(p.data) || p.data[p.pos] != 'l' {
		return nil, errors.New("expected 'l'")
	}
	p.pos++
	var out []bValue
	for p.pos < len(p.data) && p.data[p.pos] != 'e' {
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if p.pos >= len(p.data) || p.data[p.pos] != 'e' {
		return nil, errors.New("unterminated list")
	}
	p.pos++
	return out, nil
}

func (p *bencodeParser) parseDict() (map[string]bValue, error) {
	if p.pos >= len(p.data) || p.data[p.pos] != 'd' {
		return nil, errors.New("expected 'd'")
	}
	p.pos++
	out := make(map[string]bValue)
	for p.pos < len(p.data) && p.data[p.pos] != 'e' {
		k, err := p.parseBytes()
		if err != nil {
			return nil, err
		}
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		out[string(k)] = v
	}
	if p.pos >= len(p.data) || p.data[p.pos] != 'e' {
		return nil, errors.New("unterminated dict")
	}
	p.pos++
	return out, nil
}
