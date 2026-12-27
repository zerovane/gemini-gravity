package mcphub

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
)

const defaultMaxSSEEventBytes = 8 * 1024 * 1024 // 8 MiB per SSE event

type sseEvent struct {
	Event string
	Data  string
	ID    string
}

// sseReader parses W3C Server-Sent Events streams without bufio.Scanner's 64KB line limit.
type sseReader struct {
	br            *bufio.Reader
	maxEventBytes int
}

func newSSEReader(r io.Reader) *sseReader {
	return &sseReader{
		br:            bufio.NewReaderSize(r, 64*1024),
		maxEventBytes: defaultMaxSSEEventBytes,
	}
}

func (s *sseReader) Next() (sseEvent, error) {
	var ev sseEvent
	var dataLines []string
	hasFields := false
	hasData := false
	usedBytes := 0

	for {
		line, err := s.readLine(s.maxEventBytes - usedBytes)
		if err != nil && !errors.Is(err, io.EOF) {
			return sseEvent{}, err
		}
		usedBytes += len(line)

		if len(line) > 0 || err == nil {
			// Blank line dispatches the accumulated event.
			if line == "" {
				if hasFields {
					if ev.Event == "" {
						ev.Event = "message"
					}
					if hasData {
						ev.Data = strings.Join(dataLines, "\n")
					}
					return ev, nil
				}
				usedBytes = 0
				if errors.Is(err, io.EOF) {
					return sseEvent{}, io.EOF
				}
				continue
			}

			// Ignore keepalive comment lines starting with ':'
			if strings.HasPrefix(line, ":") {
				if errors.Is(err, io.EOF) {
					if hasFields {
						if ev.Event == "" {
							ev.Event = "message"
						}
						if hasData {
							ev.Data = strings.Join(dataLines, "\n")
						}
						return ev, nil
					}
					return sseEvent{}, io.EOF
				}
				continue
			}

			field := line
			val := ""
			if colon := strings.IndexByte(line, ':'); colon >= 0 {
				field = line[:colon]
				val = line[colon+1:]
				if strings.HasPrefix(val, " ") {
					val = val[1:]
				}
			}
			switch field {
			case "event":
				ev.Event = val
				hasFields = true
			case "data":
				dataLines = append(dataLines, val)
				hasData = true
				hasFields = true
			case "id":
				if !strings.ContainsRune(val, 0) {
					ev.ID = val
					hasFields = true
				}
			case "retry":
				hasFields = true
			}
		}

		if errors.Is(err, io.EOF) {
			if hasFields {
				if ev.Event == "" {
					ev.Event = "message"
				}
				if hasData {
					ev.Data = strings.Join(dataLines, "\n")
				}
				return ev, nil
			}
			return sseEvent{}, io.EOF
		}
	}
}

func (s *sseReader) readLine(budget int) (string, error) {
	if budget <= 0 {
		return "", fmt.Errorf("SSE event exceeded maximum size (%d bytes)", s.maxEventBytes)
	}
	var buf bytes.Buffer
	for {
		frag, err := s.br.ReadSlice('\n')
		if buf.Len()+len(frag) > budget {
			return "", fmt.Errorf("SSE event exceeded maximum size (%d bytes)", s.maxEventBytes)
		}
		buf.Write(frag)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		raw := buf.Bytes()
		if len(raw) > 0 && raw[len(raw)-1] == '\n' {
			raw = raw[:len(raw)-1]
		}
		if len(raw) > 0 && raw[len(raw)-1] == '\r' {
			raw = raw[:len(raw)-1]
		}
		return string(raw), err
	}
}
