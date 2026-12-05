package ingest

import (
	"io"
	"os"
	"time"
)

func nowStr() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// ReadLines reads complete (LF-terminated) lines from path starting at off,
// and returns the entries plus the new offset. Partial trailing lines are
// left for the next read.
func ReadLines(path string, off int64) ([]*Entry, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, off, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, off, err
	}
	if st.Size() < off {
		// File truncated/replaced; restart.
		off = 0
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, off, err
	}
	var (
		entries  []*Entry
		buf      []byte
		consumed int64
	)
	tmp := make([]byte, 64*1024)
	for {
		n, err := f.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			for {
				i := indexOf(buf, '\n')
				if i < 0 {
					break
				}
				line := buf[:i]
				buf = buf[i+1:]
				consumed += int64(i) + 1
				if e := ParseLine(line); e != nil {
					entries = append(entries, e)
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return entries, off + consumed, err
		}
	}
	return entries, off + consumed, nil
}

func indexOf(b []byte, c byte) int {
	for i := range b {
		if b[i] == c {
			return i
		}
	}
	return -1
}
