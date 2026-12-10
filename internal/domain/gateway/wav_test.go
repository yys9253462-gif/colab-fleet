package gateway

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func TestWAVContainerValidation(t *testing.T) {
	wav := func(order binary.ByteOrder, riff string) []byte {
		b := make([]byte, 48)
		copy(b, riff)
		order.PutUint32(b[4:], 40)
		copy(b[8:], "WAVEfmt ")
		order.PutUint32(b[16:], 16)
		order.PutUint16(b[20:], 1)
		order.PutUint16(b[22:], 1)
		order.PutUint32(b[24:], 24000)
		order.PutUint32(b[28:], 48000)
		order.PutUint16(b[32:], 2)
		order.PutUint16(b[34:], 16)
		copy(b[36:], "data")
		order.PutUint32(b[40:], 4)
		return b
	}
	le := binary.LittleEndian
	standard := wav(le, "RIFF")
	rewrite := func(offset int, value uint32) []byte {
		b := bytes.Clone(standard)
		le.PutUint32(b[offset:], value)
		return b
	}
	empty := rewrite(40, 0)[:44]
	le.PutUint32(empty[4:], 36)
	metaOnly := append(bytes.Clone(empty), []byte("JUNK\x04\x00\x00\x00test")...)
	le.PutUint32(metaOnly[4:], uint32(len(metaOnly)-8))
	stream := rewrite(40, math.MaxUint32)
	le.PutUint32(stream[4:], math.MaxUint32)
	rf64 := append(bytes.Clone(standard[:12]), make([]byte, 36)...)
	copy(rf64, "RF64")
	le.PutUint32(rf64[4:], math.MaxUint32)
	copy(rf64[12:], "ds64")
	le.PutUint32(rf64[16:], 28)
	rf64 = append(rf64, standard[12:]...)
	le.PutUint64(rf64[20:], uint64(len(rf64)-8))
	le.PutUint64(rf64[28:], 4)
	le.PutUint32(rf64[76:], math.MaxUint32)
	badRF64 := bytes.Clone(rf64)
	le.PutUint64(badRF64[28:], 8)
	badFrame := rewrite(40, 3)
	badFmt := rewrite(24, 0)
	for _, tc := range []struct {
		name string
		b    []byte
		want bool
	}{
		{"silent PCM", standard, true}, {"RIFX", wav(binary.BigEndian, "RIFX"), true},
		{"RF64 with ds64", rf64, true}, {"bounded RF64 data", badRF64, false},
		{"stream size sentinels", stream, true}, {"zero data placeholder with samples", rewrite(40, 0), true},
		{"empty data", empty, false}, {"metadata is not data", metaOnly, false},
		{"missing data", standard[:36], false}, {"truncated fmt", standard[:35], false},
		{"data beyond RIFF length", rewrite(4, 36), false}, {"short frame", badFrame, false},
		{"invalid sample rate", badFmt, false}, {"empty response", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := validWAV(tc.b); got != tc.want {
				t.Errorf("validWAV = %v, want %v", got, tc.want)
			}
		})
	}
}
