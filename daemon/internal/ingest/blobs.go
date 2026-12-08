package ingest

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// AttachDir is the root for extracted image blobs (set from config at
// startup). Empty disables extraction — base64 then stays inline in the
// stored raw json, which works but bloats transcript payloads.
var AttachDir string

// extractImageBlobs rewrites a message entry's raw jsonl: every base64
// image block is written to AttachDir/<session>/<sha256-20>.<ext> and the
// block is reduced to {type, mimeType, url}. Content-addressed, so the same
// image reposted (or re-ingested on restart) is written once. Any decode or
// write failure keeps the original block untouched — losing the message or
// its pixels is worse than a fat row.
//
// The raw is re-marshalled through map[string]any (with UseNumber so token
// counts survive exactly); key order may change, nothing else does.
// Returns (raw, changed).
func extractImageBlobs(sessionID string, raw []byte) ([]byte, bool) {
	if AttachDir == "" || !bytes.Contains(raw, []byte(`"image"`)) {
		return raw, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if dec.Decode(&doc) != nil {
		return raw, false
	}
	msg, _ := doc["message"].(map[string]any)
	if msg == nil {
		return raw, false
	}
	blocks, _ := msg["content"].([]any)
	if blocks == nil {
		return raw, false
	}
	sid := sanitizeComponent(sessionID)
	if sid == "" || sid != sessionID {
		return raw, false // unexpected session id shape — leave raw alone
	}
	changed := false
	for _, b := range blocks {
		blk, _ := b.(map[string]any)
		if blk == nil || blk["type"] != "image" {
			continue
		}
		data, _ := blk["data"].(string)
		if data == "" {
			continue // already extracted (or a block we do not own)
		}
		buf, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			continue // keep original data; pi's copy in its own jsonl is truth
		}
		mime, _ := blk["mimeType"].(string)
		sum := sha256.Sum256(buf)
		name := hex.EncodeToString(sum[:])[:20] + "." + extFor(mime)
		dir := filepath.Join(AttachDir, sid)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			continue
		}
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); err != nil {
			if err := os.WriteFile(path, buf, 0o600); err != nil {
				continue
			}
		}
		delete(blk, "data")
		blk["url"] = "/api/attachments/" + sid + "/" + name
		changed = true
	}
	if !changed {
		return raw, false
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return raw, false
	}
	return out, true
}

func extFor(mime string) string {
	switch strings.ToLower(mime) {
	case "image/png":
		return "png"
	case "image/jpeg":
		return "jpg"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	default:
		return "bin"
	}
}

// sanitizeComponent keeps path components boring: session ids are uuids,
// attachment names are hex+ext. Anything else is rejected.
func sanitizeComponent(s string) string {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return ""
		}
	}
	if s == "" || strings.Contains(s, "..") {
		return ""
	}
	return s
}

// SanitizeComponent exposes the guard to the api package (attachment route).
func SanitizeComponent(s string) string { return sanitizeComponent(s) }
