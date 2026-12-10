package gateway

import (
	"encoding/binary"
	"math"
)

func hasWAVHeader(b []byte) bool {
	if len(b) < 12 || string(b[8:12]) != "WAVE" {
		return false
	}
	switch string(b[:4]) {
	case "RIFF", "RF64", "RIFX":
		return true
	}
	return false
}

// WAV chunks can have optional metadata and an odd final byte. Non-seekable
// writers can mark the container and sample length as unknown until EOF.
func validWAV(b []byte) bool {
	if !hasWAVHeader(b) {
		return false
	}
	var order binary.ByteOrder = binary.LittleEndian
	if string(b[:4]) == "RIFX" {
		order = binary.BigEndian
	}
	end := len(b)
	if size := order.Uint32(b[4:8]); size != 0 && size != math.MaxUint32 {
		if size < 4 || uint64(size) > uint64(end-8) {
			return false
		}
		end = int(size) + 8
	}
	var blockAlign, dataBytes uint64
	var gotFormat, linear, gotDS64 bool
	dataSize64 := uint64(math.MaxUint64)
	for pos := 12; pos < end; {
		if end-pos < 8 {
			return false
		}
		id := string(b[pos : pos+4])
		size := uint64(order.Uint32(b[pos+4 : pos+8]))
		pos += 8
		remaining := uint64(end - pos)
		if id == "data" {
			switch {
			case size == math.MaxUint32 && gotDS64 && dataSize64 == 0 && followsWAVChunk(b[pos:end], order):
				size = 0
			case size == math.MaxUint32 && dataSize64 != 0 && dataSize64 != math.MaxUint64:
				size = dataSize64
			case size == math.MaxUint32:
				size = remaining
			case size == 0 && !followsWAVChunk(b[pos:end], order):
				// Some streaming writers use zero and then write raw sample frames.
				size = remaining
			}
		}
		if size > remaining {
			return false
		}
		chunk := b[pos : pos+int(size)]
		switch id {
		case "fmt ":
			if len(chunk) < 16 {
				return false
			}
			if len(chunk) != 16 && (len(chunk) < 18 || int(order.Uint16(chunk[16:18])) > len(chunk)-18) {
				return false
			}
			tag, channels := order.Uint16(chunk[:2]), uint64(order.Uint16(chunk[2:4]))
			blockAlign = uint64(order.Uint16(chunk[12:14]))
			if tag == 0 || channels == 0 || order.Uint32(chunk[4:8]) == 0 || blockAlign == 0 {
				return false
			}
			if tag == 0xfffe {
				if len(chunk) < 40 || order.Uint16(chunk[16:18]) < 22 {
					return false
				}
				tag = order.Uint16(chunk[24:26])
			}
			linear = tag == 1 || tag == 3 // integer PCM or IEEE float
			if linear {
				bits := uint64(order.Uint16(chunk[14:16]))
				if bits == 0 || blockAlign%channels != 0 || blockAlign < channels*((bits+7)/8) {
					return false
				}
			}
			gotFormat = true
		case "data":
			if gotFormat && linear && size%blockAlign != 0 {
				return false
			}
			dataBytes += size
		case "ds64":
			if string(b[:4]) != "RF64" {
				break
			}
			if len(chunk) < 28 || uint64(order.Uint32(chunk[24:28])) > (size-28)/12 {
				return false
			}
			if riffSize := order.Uint64(chunk[:8]); riffSize != 0 && riffSize != math.MaxUint64 {
				if riffSize > uint64(end-8) || riffSize+8 < uint64(pos)+size {
					return false
				}
				end = int(riffSize) + 8
			}
			dataSize64 = order.Uint64(chunk[8:16])
			gotDS64 = true
		}
		pos += int(size)
		if size%2 != 0 && pos < end {
			pos++
		}
	}
	return gotFormat && dataBytes > 0 && (!linear || dataBytes%blockAlign == 0) && (string(b[:4]) != "RF64" || gotDS64)
}

// Distinguish an empty data chunk followed by real RIFF metadata from a
// streaming zero-size placeholder followed by unframed PCM bytes.
func followsWAVChunk(b []byte, order binary.ByteOrder) bool {
	if len(b) < 8 {
		return false
	}
	for _, c := range b[:4] {
		if c < ' ' || c > '~' {
			return false
		}
	}
	return uint64(order.Uint32(b[4:8])) <= uint64(len(b)-8)
}
