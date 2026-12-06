package providers

import (
	"bufio"
	"bytes"
	"io"
)

// SSEReader parses a text/event-stream body into events.
type SSEReader struct {
	sc *bufio.Scanner
}

func NewSSEReader(r io.Reader) *SSEReader {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	return &SSEReader{sc: sc}
}

// Next returns the next event's name and data. Multi-line data is joined with
// newlines. It returns io.EOF when the stream ends.
func (s *SSEReader) Next() (event string, data []byte, err error) {
	hasData := false
	for s.sc.Scan() {
		line := s.sc.Bytes()
		if len(line) == 0 {
			if hasData {
				return event, data, nil
			}
			event = ""
			continue
		}
		if line[0] == ':' { // comment / keep-alive
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			event = string(value)
		case "data":
			if hasData {
				data = append(data, '\n')
			}
			data = append(data, value...)
			hasData = true
		}
	}
	if err := s.sc.Err(); err != nil {
		return "", nil, err
	}
	if hasData {
		return event, data, nil
	}
	return "", nil, io.EOF
}
