package main

import "io"

// nalReader parses H264 Annex-B byte stream and returns individual NAL units.
// Start codes (0x00 0x00 0x01 or 0x00 0x00 0x00 0x01) are stripped from the output.
type nalReader struct {
	r   io.Reader
	buf []byte
}

func newNALReader(r io.Reader) *nalReader {
	return &nalReader{r: r}
}

// next returns the raw bytes of the next NAL unit (without start code).
// Blocks until data is available. Returns io.EOF when the stream ends.
func (n *nalReader) next() ([]byte, error) {
	const chunk = 32 * 1024

	for {
		// Try to carve a complete NAL from the buffer.
		if nal, rest, ok := extractNAL(n.buf); ok {
			n.buf = rest
			return nal, nil
		}

		// Need more data.
		tmp := make([]byte, chunk)
		nr, err := n.r.Read(tmp)
		if nr > 0 {
			n.buf = append(n.buf, tmp[:nr]...)
		}
		if err != nil {
			// Flush whatever remains as the last NAL.
			if sc := firstStartCode(n.buf); sc >= 0 {
				scLen := startCodeLen(n.buf[sc:])
				if sc+scLen < len(n.buf) {
					return n.buf[sc+scLen:], err
				}
			}
			return nil, err
		}
	}
}

// extractNAL attempts to carve out one complete NAL unit from data.
// A NAL unit is the bytes between two consecutive start codes.
func extractNAL(data []byte) (nal, rest []byte, ok bool) {
	first := firstStartCode(data)
	if first < 0 {
		return nil, data, false
	}
	scLen := startCodeLen(data[first:])
	after := data[first+scLen:]

	second := firstStartCode(after)
	if second < 0 {
		return nil, data, false
	}
	return after[:second], data[first+scLen+second:], true
}

// firstStartCode returns the index of the first Annex-B start code in data,
// or -1 if none is found.
func firstStartCode(data []byte) int {
	for i := 0; i+2 < len(data); i++ {
		if data[i] != 0 || data[i+1] != 0 {
			continue
		}
		if i+3 < len(data) && data[i+2] == 0 && data[i+3] == 1 {
			return i // 4-byte start code
		}
		if data[i+2] == 1 {
			return i // 3-byte start code
		}
	}
	return -1
}

// startCodeLen returns the length of the Annex-B start code at the start of data.
func startCodeLen(data []byte) int {
	if len(data) >= 4 && data[0] == 0 && data[1] == 0 && data[2] == 0 && data[3] == 1 {
		return 4
	}
	return 3
}
