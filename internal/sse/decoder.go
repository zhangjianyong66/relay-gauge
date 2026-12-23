package sse

import "bytes"

// Decoder separates SSE frames across reads. The visit callback receives a
// borrowed frame with normalized LF line endings and can stop decoding.
type Decoder struct {
	// MaxFrameBytes discards oversized frames when positive.
	MaxFrameBytes int
	// DelayCR waits for the optional LF before confirming CR-only line endings.
	DelayCR bool

	frame        []byte
	hasLineData  bool
	pendingCR    bool
	discardFrame bool
}

func (d *Decoder) Decode(chunk []byte, ended bool, visit func([]byte) bool) bool {
	for _, value := range chunk {
		if d.pendingCR {
			d.pendingCR = false
			if d.DelayCR && d.readByte('\n', visit) {
				return true
			}
			if value == '\n' {
				continue
			}
		}
		if value == '\r' {
			d.pendingCR = true
			if d.DelayCR {
				continue
			}
			value = '\n'
		}
		if d.readByte(value, visit) {
			return true
		}
	}
	if d.DelayCR && ended && d.pendingCR {
		d.pendingCR = false
		return d.readByte('\n', visit)
	}
	return false
}

func (d *Decoder) readByte(value byte, visit func([]byte) bool) bool {
	if value == '\n' && !d.hasLineData {
		stop := !d.discardFrame && visit(d.frame)
		d.frame = d.frame[:0]
		d.discardFrame = false
		return stop
	}
	d.hasLineData = value != '\n'
	if !d.discardFrame {
		if d.MaxFrameBytes > 0 && len(d.frame) == d.MaxFrameBytes {
			d.discardFrame = true
		} else {
			d.frame = append(d.frame, value)
		}
	}
	return false
}

func Fields(frame []byte) (name string, data []byte) {
	for len(frame) > 0 {
		line, rest, _ := bytes.Cut(frame, []byte{'\n'})
		frame = rest
		field, value, _ := bytes.Cut(line, []byte{':'})
		value = bytes.TrimPrefix(value, []byte{' '})
		switch string(field) {
		case "event":
			name = string(value)
		case "data":
			data = append(data, value...)
			data = append(data, '\n')
		}
	}
	return name, data
}
