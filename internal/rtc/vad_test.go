package rtc

import "testing"

// feed pushes pcm in 20 ms frames and returns how many utterances started and the
// utterances that finished.
func feed(s *segmenter, pcm []int16) (starts int, utterances [][]int16) {
	return feedWith(s, pcm, idle)
}

func feedWith(s *segmenter, pcm []int16, sens sensitivity) (starts int, utterances [][]int16) {
	for len(pcm) > 0 {
		n := min(samplesPerTick, len(pcm))
		started, u := s.push(pcm[:n], sens)
		if started {
			starts++
		}
		if u != nil {
			utterances = append(utterances, u)
		}
		pcm = pcm[n:]
	}
	return starts, utterances
}

func noise(seconds float64, amplitude int16) []int16 {
	pcm := make([]int16, int(seconds*sampleRate))
	for i := range pcm {
		if i%2 == 0 {
			pcm[i] = amplitude
		} else {
			pcm[i] = -amplitude
		}
	}
	return pcm
}

func TestSegmenterSilence(t *testing.T) {
	if starts, us := feed(newSegmenter(), noise(3, 50)); starts != 0 || len(us) != 0 {
		t.Fatalf("silence gave %d starts, %d utterances", starts, len(us))
	}
}

func TestSegmenterUtterance(t *testing.T) {
	s := newSegmenter()
	feed(s, noise(1, 50)) // learn the background
	pcm := append(tone(1, sampleRate, 8000), noise(1, 50)...)
	starts, us := feed(s, pcm)
	if starts != 1 || len(us) != 1 {
		t.Fatalf("got %d starts, %d utterances", starts, len(us))
	}
	// The utterance has the speech, some preroll and the closing pause, not the whole second of quiet after it.
	if got := len(us[0]); got < sampleRate || got > sampleRate+preroll+endSilence+samplesPerTick {
		t.Fatalf("utterance is %d samples", got)
	}
}

func TestSegmenterDropsBlip(t *testing.T) {
	pcm := append(tone(0.1, sampleRate, 8000), noise(1, 50)...)
	if starts, us := feed(newSegmenter(), pcm); starts != 1 || len(us) != 0 {
		t.Fatalf("blip gave %d starts, %d utterances", starts, len(us))
	}
}

func TestSegmenterLoudBackground(t *testing.T) {
	s := newSegmenter()
	// A steady hum just above the fixed floor is learned as noise, not taken as speech.
	if _, us := feed(s, noise(0.02, 200)); len(us) != 0 {
		t.Fatal("hum taken as speech")
	}
	feed(s, noise(5, 200))
	if starts, _ := feed(s, noise(2, 400)); starts != 0 {
		t.Fatalf("hum slightly louder than learned noise started %d utterances", starts)
	}
}

func TestSegmenterMaxLength(t *testing.T) {
	_, us := feed(newSegmenter(), tone(31, sampleRate, 8000))
	if len(us) != 1 || len(us[0]) < maxUtterance {
		t.Fatalf("got %d utterances", len(us))
	}
}

// While the assistant talks, its echo and short noises do not interrupt it; the caller
// speaking up does.
func TestSegmenterBargeIn(t *testing.T) {
	s := newSegmenter()
	feed(s, noise(1, 50))
	if starts, _ := feedWith(s, noise(2, 700), overSpeech); starts != 0 {
		t.Fatal("echo below the barge-in floor interrupted")
	}
	if starts, _ := feedWith(s, append(tone(0.2, sampleRate, 8000), noise(1, 50)...), overSpeech); starts != 0 {
		t.Fatal("a 0.2 s noise interrupted")
	}
	if s.noise > 100 {
		t.Fatalf("echo learned as noise: floor %.0f", s.noise)
	}
	starts, us := feedWith(s, append(tone(0.8, sampleRate, 8000), noise(1, 50)...), overSpeech)
	if starts != 1 || len(us) != 1 {
		t.Fatalf("speaking up gave %d starts, %d utterances", starts, len(us))
	}

	// While it only thinks there is no echo: normal loudness, but still a deliberate run.
	if starts, _ := feedWith(s, append(noise(0.1, 2000), noise(1, 50)...), busy); starts != 0 {
		t.Fatal("a click interrupted the thinking")
	}
	if starts, _ := feedWith(s, append(noise(0.5, 2000), noise(1, 50)...), busy); starts != 1 {
		t.Fatal("speech did not interrupt the thinking")
	}
}

// The dips between syllables do not reset a barge-in run.
func TestSegmenterBargeInSyllables(t *testing.T) {
	s := newSegmenter()
	feed(s, noise(1, 50))
	var speech []int16
	for i := 0; i < 6; i++ { // 80 ms voiced, 20 ms dip
		speech = append(speech, tone(0.08, sampleRate, 8000)...)
		speech = append(speech, noise(0.02, 50)...)
	}
	if starts, _ := feedWith(s, speech, overSpeech); starts != 1 {
		t.Fatal("broken-up speech did not interrupt")
	}
}
