package channel

import "bytes"

// Only accounting is size limited. Resume at the next blank line after an
// oversized event, even if its terminating CRLF is split across reads.
const maxObservedBytes = 1 << 20

type observationIssues uint8

const (
	observationGap observationIssues = 1 << iota
	observationOversize
	observationDecode
	observationPanic
)

type eventParser struct {
	line, data                 []byte
	event                      string
	skip, hasLine, cr, started bool
}

func (p *eventParser) feed(chunk []byte, observe func(string, []byte) error) observationIssues {
	var issues observationIssues
	for len(chunk) > 0 {
		if p.cr {
			p.cr = false
			if chunk[0] == '\n' {
				chunk = chunk[1:]
				continue
			}
		}
		end := bytes.IndexAny(chunk, "\r\n")
		n := end
		if n < 0 {
			n = len(chunk)
		}
		if n > 0 {
			p.hasLine = true
			if len(p.data)+len(p.line)+n > maxObservedBytes {
				p.skip = true
				issues |= observationOversize
			}
			if !p.skip {
				p.line = append(p.line, chunk[:n]...)
			}
		}
		if end < 0 {
			break
		}
		p.cr = chunk[end] == '\r'
		chunk = chunk[end+1:]
		if !p.hasLine {
			if !p.skip && len(p.data) > 0 {
				data := p.data[:len(p.data)-1]
				if len(data) > 0 && !bytes.Equal(data, []byte("[DONE]")) && observe(p.event, data) != nil {
					issues |= observationDecode
				}
			}
			p.data = p.data[:0]
			p.event = ""
			p.skip = false
		} else if !p.skip {
			line := p.line
			if !p.started {
				line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf"))
			}
			name, value, _ := bytes.Cut(line, []byte(":"))
			value = bytes.TrimPrefix(value, []byte(" "))
			switch string(name) {
			case "event":
				p.event = string(value)
			case "data":
				p.data = append(p.data, value...)
				p.data = append(p.data, '\n')
			}
		}
		p.started = true
		p.hasLine = false
		p.line = p.line[:0]
	}
	return issues
}
