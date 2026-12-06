package rtc

import (
	"bytes"
	"context"
	"testing"
	"time"
)

// A filler said while the answer is prepared plays first; the reply follows it, whole.
func TestSayThenReply(t *testing.T) {
	s := &Session{ID: "t"}
	filler := encodeWAV(tone(0.06, sampleRate, 4000), sampleRate) // 3 frames
	reply := encodeWAV(tone(0.04, sampleRate, 12000), sampleRate) // 2 frames
	fillerFrames, _ := speechFrames(filler)
	replyFrames, _ := speechFrames(reply)

	ctx := context.Background()
	s.say(ctx, filler)
	s.nextFrame() // the filler has started when the answer is ready
	played := make(chan struct{})
	go func() {
		defer close(played)
		frames, _ := speechFrames(reply)
		s.play(ctx, frames)
	}()

	var got [][]byte
	deadline := time.After(2 * time.Second)
	for len(got) < 4 {
		select {
		case <-deadline:
			t.Fatalf("got %d frames", len(got))
		default:
		}
		if f := s.nextFrame(); !bytes.Equal(f, silenceFrame) {
			got = append(got, f)
		} else {
			time.Sleep(time.Millisecond) // play has not queued the reply yet
		}
	}
	want := append(append([][]byte{}, fillerFrames[1:]...), replyFrames...)
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("frame %d is not the expected %s frame", i, map[bool]string{true: "filler", false: "reply"}[i < 2])
		}
	}
	select {
	case <-played:
	case <-time.After(2 * time.Second):
		t.Fatal("play did not return after the reply was sent")
	}
	if !bytes.Equal(s.nextFrame(), silenceFrame) {
		t.Fatal("frames left over")
	}
}

// Nothing is said once the turn is over, and barge-in drops a filler being said.
func TestSayStops(t *testing.T) {
	s := &Session{ID: "t"}
	speech := encodeWAV(tone(0.1, sampleRate, 4000), sampleRate)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.say(ctx, speech)
	if !bytes.Equal(s.nextFrame(), silenceFrame) {
		t.Fatal("said after the turn ended")
	}

	s.say(context.Background(), speech)
	if !s.stop() {
		t.Fatal("stop found nothing to stop")
	}
	if !bytes.Equal(s.nextFrame(), silenceFrame) {
		t.Fatal("filler still playing after barge-in")
	}

	s.say(context.Background(), []byte("not a wav")) // logged and skipped
	if !bytes.Equal(s.nextFrame(), silenceFrame) {
		t.Fatal("bad audio played")
	}
}

// A reply with no frames does not wait forever.
func TestPlayNothing(t *testing.T) {
	s := &Session{ID: "t"}
	done := make(chan struct{})
	go func() { s.play(context.Background(), nil); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("play of nothing blocked")
	}
}
