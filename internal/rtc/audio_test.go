package rtc

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func tone(seconds float64, rate int, amplitude float64) []int16 {
	pcm := make([]int16, int(seconds*float64(rate)))
	for i := range pcm {
		pcm[i] = int16(amplitude * math.Sin(2*math.Pi*440*float64(i)/float64(rate)))
	}
	return pcm
}

func TestMulawRoundTrip(t *testing.T) {
	if got := mulawEncode(0); got != 0xFF {
		t.Fatalf("encode(0) = %#x, want 0xFF", got)
	}
	for _, s := range []int16{0, 1, -1, 100, -100, 1000, -1000, 8000, -8000, 32767, -32768} {
		got := mulawDecode(mulawEncode(s))
		// μ-law keeps about 3% relative precision, plus a small step near zero.
		if diff := math.Abs(float64(got) - float64(s)); diff > math.Max(16, math.Abs(float64(s))*0.07) {
			t.Errorf("round trip %d -> %d", s, got)
		}
	}
	for b := 0; b < 256; b++ { // decode then encode is exact (0x7F is -0, same as 0xFF)
		if b == 0x7F {
			continue
		}
		if got := mulawEncode(mulawDecode(byte(b))); got != byte(b) {
			t.Errorf("encode(decode(%#x)) = %#x", b, got)
		}
	}
}

func TestWAVRoundTrip(t *testing.T) {
	in := tone(0.1, 16000, 10000)
	out, rate, err := decodeWAV(encodeWAV(in, 16000))
	if err != nil {
		t.Fatal(err)
	}
	if rate != 16000 || len(out) != len(in) || out[10] != in[10] {
		t.Fatalf("got rate %d, %d samples", rate, len(out))
	}
}

func TestDecodeWAVStereoWithExtraChunk(t *testing.T) {
	var buf bytes.Buffer
	w := func(v any) { _ = binary.Write(&buf, binary.LittleEndian, v) }
	buf.WriteString("RIFF")
	w(uint32(0))
	buf.WriteString("WAVE")
	buf.WriteString("LIST") // an odd-sized chunk before fmt, padded
	w(uint32(3))
	buf.Write([]byte{1, 2, 3, 0})
	buf.WriteString("fmt ")
	w(uint32(16))
	w(uint16(1))
	w(uint16(2))
	w(uint32(24000))
	w(uint32(24000 * 4))
	w(uint16(4))
	w(uint16(16))
	buf.WriteString("data")
	w(uint32(0xFFFFFFFF)) // streamed: size unknown
	w([]int16{100, 300, -50, -150})

	pcm, rate, err := decodeWAV(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if rate != 24000 || len(pcm) != 2 || pcm[0] != 200 || pcm[1] != -100 {
		t.Fatalf("got %v at %d Hz", pcm, rate)
	}
}

func TestDecodeWAVRejects(t *testing.T) {
	for name, data := range map[string][]byte{
		"empty":   nil,
		"not wav": []byte("hello world, not audio"),
		"8-bit":   append(encodeWAV(nil, 8000)[:34:34], append([]byte{8, 0}, encodeWAV(nil, 8000)[36:]...)...),
	} {
		if _, _, err := decodeWAV(data); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestResample(t *testing.T) {
	in := tone(1, 24000, 10000)
	down := resample(in, 24000, 8000)
	if len(down) != 8000 {
		t.Fatalf("24k->8k: %d samples", len(down))
	}
	// A 440 Hz tone survives: still loud after averaging three samples.
	if rms := frameRMS(down); rms < 6000 {
		t.Fatalf("tone lost: rms %.0f", rms)
	}
	if up := resample(in[:8000], 8000, 16000); len(up) != 16000 {
		t.Fatalf("8k->16k: %d samples", len(up))
	}
}

func TestSpeechFrames(t *testing.T) {
	frames, err := speechFrames(encodeWAV(tone(0.105, 22050, 8000), 22050))
	if err != nil {
		t.Fatal(err)
	}
	// 0.105 s at 8 kHz is 840 samples: five full frames and one padded.
	if len(frames) != 6 {
		t.Fatalf("%d frames", len(frames))
	}
	for i, f := range frames {
		if len(f) != samplesPerTick {
			t.Fatalf("frame %d has %d bytes", i, len(f))
		}
	}
	if last := frames[5]; last[len(last)-1] != 0xFF {
		t.Fatalf("last frame not padded with silence")
	}
}
