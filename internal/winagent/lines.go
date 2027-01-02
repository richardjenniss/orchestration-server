package winagent

import (
	"bufio"
	"bytes"
	"errors"
)

// splitLines also ends a line at a carriage return, which programs use to
// draw a progress bar over itself. Windows ends lines with both characters.
func splitLines(b []byte, eof bool) (int, []byte, error) {
	i := bytes.IndexAny(b, "\r\n")
	switch {
	case i >= 0 && b[i] == '\r' && i+1 == len(b) && !eof:
		return 0, nil, nil // the other half may come next
	case i >= 0 && b[i] == '\r' && i+1 < len(b) && b[i+1] == '\n':
		return i + 2, b[:i], nil
	case i >= 0:
		return i + 1, b[:i], nil
	case eof && len(b) > 0:
		return len(b), b, nil
	}
	return 0, nil, nil
}

// readLine is for what comes from a program that a person controls.
func readLine(r *bufio.Reader, limit int) ([]byte, error) {
	var out []byte
	for {
		b, err := r.ReadSlice('\n')
		if out = append(out, b...); err == nil {
			return out, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
		if len(out) > limit {
			return nil, errors.New("the answer is too long")
		}
	}
}
