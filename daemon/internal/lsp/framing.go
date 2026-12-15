package lsp

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// LSP base protocol: "Content-Length: <n>\r\n[...]\r\n\r\n<n bytes>". The
// daemon owns this framing in both directions — websocket clients speak bare
// JSON-RPC objects, one per message (docs/protocol-v2.md §2).

func writeFrame(w io.Writer, body []byte) error {
	head := "Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n"
	_, err := w.Write(append([]byte(head), body...))
	return err
}

// readFrame parses one framed message. io.EOF means the child is gone.
func readFrame(r *bufio.Reader) ([]byte, error) {
	length := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue // unknown header, the base protocol says ignore it
		}
		if strings.EqualFold(strings.TrimSpace(k), "content-length") {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil || n < 0 {
				return nil, fmt.Errorf("bad content-length %q", v)
			}
			length = n
		}
	}
	if length < 0 {
		return nil, io.ErrUnexpectedEOF
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}
