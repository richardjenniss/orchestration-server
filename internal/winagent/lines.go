package winagent

import "bytes"

// splitLines also ends a line at a carriage return, which programs use to
// draw a progress bar over itself.
func splitLines(b []byte, eof bool) (int, []byte, error) {
	if i := bytes.IndexAny(b, "\r\n"); i >= 0 {
		return i + 1, b[:i], nil
	}
	if eof && len(b) > 0 {
		return len(b), b, nil
	}
	return 0, nil, nil
}
