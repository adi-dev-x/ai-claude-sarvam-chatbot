package rtc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

// Audio on the WebRTC side is G.711 μ-law (PCMU): 8 kHz mono, 20 ms per packet. Every
// browser supports it and it needs no cgo, unlike Opus. The same format is what phone lines
// carry, so the telephony channel can reuse these helpers.
const (
	sampleRate     = 8000
	frameDuration  = 20 * time.Millisecond
	samplesPerTick = sampleRate * int(frameDuration/time.Millisecond) / 1000 // 160
)

// silenceFrame is 20 ms of μ-law silence.
var silenceFrame = bytes.Repeat([]byte{0xFF}, samplesPerTick)

const (
	mulawBias = 0x84
	mulawClip = 32635
)

// mulawEncode converts one 16-bit linear PCM sample to G.711 μ-law.
func mulawEncode(s int16) byte {
	sample := int(s)
	sign := 0
	if sample < 0 {
		sample = -sample
		sign = 0x80
	}
	if sample > mulawClip {
		sample = mulawClip
	}
	sample += mulawBias

	exponent := 7
	for mask := 0x4000; sample&mask == 0 && exponent > 0; mask >>= 1 {
		exponent--
	}
	mantissa := (sample >> (exponent + 3)) & 0x0F
	return ^byte(sign | exponent<<4 | mantissa)
}

// mulawDecode converts one G.711 μ-law byte to 16-bit linear PCM.
func mulawDecode(u byte) int16 {
	u = ^u
	exponent := (u >> 4) & 0x07
	mantissa := u & 0x0F
	sample := ((int(mantissa) << 3) + mulawBias) << exponent
	sample -= mulawBias
	if u&0x80 != 0 {
		sample = -sample
	}
	return int16(sample)
}

func decodeMulaw(payload []byte) []int16 {
	pcm := make([]int16, len(payload))
	for i, b := range payload {
		pcm[i] = mulawDecode(b)
	}
	return pcm
}

func encodeMulaw(pcm []int16) []byte {
	out := make([]byte, len(pcm))
	for i, s := range pcm {
		out[i] = mulawEncode(s)
	}
	return out
}

// encodeWAV wraps 16-bit mono PCM in a WAV header.
func encodeWAV(pcm []int16, rate int) []byte {
	dataSize := len(pcm) * 2
	var buf bytes.Buffer
	buf.Grow(44 + dataSize)
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16)) // fmt chunk size
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))  // PCM
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))  // mono
	_ = binary.Write(&buf, binary.LittleEndian, uint32(rate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(rate*2)) // byte rate
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))      // block align
	_ = binary.Write(&buf, binary.LittleEndian, uint16(16))     // bits per sample
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dataSize))
	_ = binary.Write(&buf, binary.LittleEndian, pcm)
	return buf.Bytes()
}

// decodeWAV reads a 16-bit PCM WAV file and returns its samples mixed down to mono, with
// the sample rate.
func decodeWAV(data []byte) ([]int16, int, error) {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, 0, errors.New("not a WAV file")
	}
	var (
		channels, bits int
		rate           int
		haveFormat     bool
	)
	for pos := 12; pos+8 <= len(data); {
		id := string(data[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		body := data[pos+8:]
		switch id {
		case "fmt ":
			if size < 16 || len(body) < 16 {
				return nil, 0, errors.New("WAV format chunk too short")
			}
			format := binary.LittleEndian.Uint16(body[0:2])
			if format != 1 && format != 0xFFFE { // PCM or WAVE_FORMAT_EXTENSIBLE
				return nil, 0, fmt.Errorf("WAV encoding %d is not PCM", format)
			}
			channels = int(binary.LittleEndian.Uint16(body[2:4]))
			rate = int(binary.LittleEndian.Uint32(body[4:8]))
			bits = int(binary.LittleEndian.Uint16(body[14:16]))
			haveFormat = true
		case "data":
			if !haveFormat {
				return nil, 0, errors.New("WAV data before format")
			}
			if bits != 16 || channels < 1 || rate <= 0 {
				return nil, 0, fmt.Errorf("unsupported WAV: %d-bit, %d channels, %d Hz", bits, channels, rate)
			}
			// Streamed WAVs may leave the size at 0 or 0xFFFFFFFF: take what is there.
			if size == 0 || size > len(body) {
				size = len(body)
			}
			frames := size / (2 * channels)
			pcm := make([]int16, frames)
			for i := range pcm {
				sum := 0
				for c := 0; c < channels; c++ {
					off := (i*channels + c) * 2
					sum += int(int16(binary.LittleEndian.Uint16(body[off : off+2])))
				}
				pcm[i] = int16(sum / channels)
			}
			return pcm, rate, nil
		}
		pos += 8 + size + size%2 // chunks are padded to an even size
	}
	return nil, 0, errors.New("WAV has no data")
}

// resample converts pcm from rate from to rate to. Downsampling averages the input samples
// each output sample covers, which also filters out most of what would alias; upsampling
// interpolates linearly.
func resample(pcm []int16, from, to int) []int16 {
	if from == to || len(pcm) == 0 {
		return pcm
	}
	n := int(int64(len(pcm)) * int64(to) / int64(from))
	out := make([]int16, n)
	ratio := float64(from) / float64(to)
	for j := range out {
		if ratio > 1 {
			start := int(float64(j) * ratio)
			end := int(float64(j+1) * ratio)
			if end > len(pcm) {
				end = len(pcm)
			}
			if end <= start {
				end = start + 1
			}
			sum := 0
			for _, s := range pcm[start:end] {
				sum += int(s)
			}
			out[j] = int16(sum / (end - start))
			continue
		}
		pos := float64(j) * ratio
		i := int(pos)
		if i+1 >= len(pcm) {
			out[j] = pcm[len(pcm)-1]
			continue
		}
		frac := pos - float64(i)
		out[j] = int16(float64(pcm[i])*(1-frac) + float64(pcm[i+1])*frac)
	}
	return out
}

// speechFrames turns a WAV file into 20 ms μ-law frames ready to send.
func speechFrames(wav []byte) ([][]byte, error) {
	pcm, rate, err := decodeWAV(wav)
	if err != nil {
		return nil, err
	}
	encoded := encodeMulaw(resample(pcm, rate, sampleRate))
	frames := make([][]byte, 0, len(encoded)/samplesPerTick+1)
	for len(encoded) > 0 {
		n := min(samplesPerTick, len(encoded))
		frame := encoded[:n]
		if n < samplesPerTick { // pad the last frame with silence
			frame = append(append([]byte(nil), frame...), silenceFrame[n:]...)
		}
		frames = append(frames, frame)
		encoded = encoded[n:]
	}
	return frames, nil
}
