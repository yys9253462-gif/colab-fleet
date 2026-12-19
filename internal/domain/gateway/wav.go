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

// allowOnlySingleZeroPadTrailing 校验声明的容器结束位置后最多只允许 1 字节零对齐填充，拦截尾随多态载荷。
func allowOnlySingleZeroPadTrailing(b []byte, end int) bool {
	if len(b) <= end {
		return true
	}
	return len(b)-end == 1 && b[end] == 0
}

// validWAV 严格校验 RIFF/RF64/RIFX WAV 容器结构、声道/采样率/字节率/位深与采样帧对齐。
// 兼容可选元数据块、奇数末字节填充与非寻址流式写手使用 0 或 0xffffffff 占位长度的场景。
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
		if !allowOnlySingleZeroPadTrailing(b, end) {
			return false
		}
	}
	var blockAlign, dataBytes uint64
	var gotFormat, linear, gotDS64 bool
	var dataChunkSizes []uint64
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
			// RF64 ds64 显式声明 dataSize64（含 0）时严格采信，严禁掉入 remaining 吞入尾随垃圾字节。
			case size == math.MaxUint32 && gotDS64 && dataSize64 != math.MaxUint64:
				size = dataSize64
			case size == math.MaxUint32:
				size = remaining
			case size == 0 && !followsWAVChunk(b[pos:end], order):
				// 流式写手有时先写入 0 长度占位，再直接续写原始采样帧。
				size = remaining
			}
		}
		if size > remaining {
			return false
		}
		chunk := b[pos : pos+int(size)]
		switch id {
		case "fmt ":
			// 拒绝重复 fmt 块覆盖声道/位深定义。
			if gotFormat {
				return false
			}
			if len(chunk) < 16 {
				return false
			}
			if len(chunk) != 16 && (len(chunk) < 18 || int(order.Uint16(chunk[16:18])) > len(chunk)-18) {
				return false
			}
			tag := order.Uint16(chunk[:2])
			channels := uint64(order.Uint16(chunk[2:4]))
			sampleRate := uint64(order.Uint32(chunk[4:8]))
			byteRate := uint64(order.Uint32(chunk[8:12]))
			blockAlign = uint64(order.Uint16(chunk[12:14]))
			if tag == 0 || channels == 0 || sampleRate == 0 || byteRate == 0 || blockAlign == 0 {
				return false
			}
			if tag == 0xfffe {
				if len(chunk) < 40 || order.Uint16(chunk[16:18]) < 22 {
					return false
				}
				tag = order.Uint16(chunk[24:26])
			}
			linear = tag == 1 || tag == 3 // 整数 PCM 或 IEEE 浮点
			if linear {
				bits := uint64(order.Uint16(chunk[14:16]))
				if !isStandardLinearWAVBits(tag, bits) {
					return false
				}
				expectedAlign := channels * (bits / 8)
				if blockAlign != expectedAlign || byteRate != sampleRate*blockAlign {
					return false
				}
			}
			gotFormat = true
		case "data":
			if gotFormat && linear && size%blockAlign != 0 {
				return false
			}
			dataChunkSizes = append(dataChunkSizes, size)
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
				if !allowOnlySingleZeroPadTrailing(b, end) {
					return false
				}
			}
			dataSize64 = order.Uint64(chunk[8:16])
			gotDS64 = true
		}
		pos += int(size)
		if size%2 != 0 && pos < end {
			pos++
		}
	}
	if !gotFormat || dataBytes == 0 || (string(b[:4]) == "RF64" && !gotDS64) {
		return false
	}
	if linear {
		// 无论 fmt 位于 data 之前还是之后，所有独立 data 块均须严格按采样帧对齐。
		for _, sz := range dataChunkSizes {
			if sz%blockAlign != 0 {
				return false
			}
		}
		if dataBytes%blockAlign != 0 {
			return false
		}
	}
	return true
}

func isStandardLinearWAVBits(tag uint16, bits uint64) bool {
	if tag == 1 {
		return bits == 8 || bits == 16 || bits == 24 || bits == 32
	}
	if tag == 3 {
		return bits == 32 || bits == 64
	}
	return false
}

func isKnownRIFFSubChunkID(id string) bool {
	switch id {
	case "fmt ", "data", "LIST", "JUNK", "junk", "PAD ", "fact", "cue ",
		"plst", "labl", "note", "ltxt", "smpl", "inst", "bext",
		"id3 ", "ID3 ", "PEAK", "FLLR", "DISP", "INFO", "ds64":
		return true
	default:
		return false
	}
}

// followsWAVChunk 识别紧随零长度 data 块后的真实 RIFF 子块，避免将 ASCII 样式 PCM 采样误判为元数据块。
func followsWAVChunk(b []byte, order binary.ByteOrder) bool {
	if len(b) < 8 || !isKnownRIFFSubChunkID(string(b[:4])) {
		return false
	}
	chunkSize := uint64(order.Uint32(b[4:8]))
	if chunkSize > uint64(len(b)-8) {
		return false
	}
	next := 8 + int(chunkSize)
	if chunkSize%2 != 0 && next < len(b) {
		next++
	}
	return next == len(b) || (len(b)-next >= 8 && isKnownRIFFSubChunkID(string(b[next:next+4])))
}
