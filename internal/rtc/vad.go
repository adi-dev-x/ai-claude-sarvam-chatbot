package rtc

import "math"

// Utterance detection on the caller's audio. A frame is voiced when its loudness is well
// above the background noise, which is learned while the caller is quiet. An utterance
// starts after a short run of voiced audio and ends after a pause.
//
// While the assistant is busy, a start interrupts it (barge-in), so it takes more: a
// longer run, and while the assistant is talking, a louder voice than the echo of its own
// speech that the browser's echo canceller lets through.
const (
	minVoiceRMS     = 300.0 // never treat quieter frames as speech, however quiet the line
	noiseMultiplier = 3.0   // voiced = louder than this many times the noise floor
	startVoiced     = 60 * sampleRate / 1000
	endSilence      = 700 * sampleRate / 1000 // a pause this long ends the utterance
	minSpeech       = 250 * sampleRate / 1000 // shorter bursts (a cough, a click) are dropped
	maxUtterance    = 30 * sampleRate         // cut off a monologue here
	preroll         = 300 * sampleRate / 1000 // audio kept from before the start

	bargeInVoiced = 300 * sampleRate / 1000 // run that interrupts the assistant
	bargeInRMS    = 900.0                   // the floor while it talks: above residual echo
)

// sensitivity is how readily an utterance starts.
type sensitivity struct {
	minRMS   float64 // quieter frames are never voiced
	startRun int     // voiced samples (net of quiet ones) that start an utterance
	learn    bool    // learn the noise floor from quiet frames
}

var (
	// idle: the assistant waits for a question.
	idle = sensitivity{minRMS: minVoiceRMS, startRun: startVoiced, learn: true}
	// busy: it is working on an answer; the caller has to mean it to interrupt.
	busy = sensitivity{minRMS: minVoiceRMS, startRun: bargeInVoiced, learn: true}
	// overSpeech: it is talking, so its echo may be on the line; that is not learned as
	// noise, or the floor would stay high after it stops.
	overSpeech = sensitivity{minRMS: bargeInRMS, startRun: bargeInVoiced, learn: false}
)

// segmenter turns a stream of 8 kHz PCM frames into utterances. Not safe for concurrent use.
type segmenter struct {
	noise     float64
	speaking  bool
	voicedRun int     // consecutive voiced samples before the start
	buf       []int16 // preroll while waiting, the utterance while speaking
	voiced    int     // voiced samples in the utterance
	silence   int     // trailing unvoiced samples
}

func newSegmenter() *segmenter {
	return &segmenter{noise: 100}
}

// push adds one frame; sens decides how readily an utterance starts. started is true on
// the frame the caller began speaking; utterance is the finished utterance, on the frame
// it ended.
func (s *segmenter) push(frame []int16, sens sensitivity) (started bool, utterance []int16) {
	if len(frame) == 0 {
		return false, nil
	}
	rms := frameRMS(frame)
	voiced := rms > math.Max(minVoiceRMS, s.noise*noiseMultiplier)

	if !s.speaking {
		if rms <= math.Max(sens.minRMS, s.noise*noiseMultiplier) {
			if sens.learn && !voiced {
				s.noise = 0.95*s.noise + 0.05*rms
			}
			// Quiet frames wear the run down rather than end it, so the dips between
			// syllables do not keep a longer run from ever being reached.
			s.voicedRun = max(0, s.voicedRun-len(frame))
		} else {
			s.voicedRun += len(frame)
		}
		s.buf = append(s.buf, frame...)
		if s.voicedRun >= sens.startRun {
			s.speaking, s.voiced, s.silence = true, s.voicedRun, 0
			return true, nil
		}
		if over := len(s.buf) - preroll; over > 0 {
			s.buf = append(s.buf[:0], s.buf[over:]...)
		}
		return false, nil
	}

	s.buf = append(s.buf, frame...)
	if voiced {
		s.voiced += len(frame)
		s.silence = 0
	} else {
		s.silence += len(frame)
	}
	if s.silence < endSilence && len(s.buf) < maxUtterance {
		return false, nil
	}
	if s.voiced >= minSpeech {
		utterance = s.buf
	}
	s.speaking, s.voicedRun, s.voiced, s.silence = false, 0, 0, 0
	s.buf = nil
	return false, utterance
}

// inUtterance reports whether an utterance has started and not ended.
func (s *segmenter) inUtterance() bool { return s.speaking }

// reset drops any partial utterance; the noise floor is kept.
func (s *segmenter) reset() {
	s.speaking, s.voicedRun, s.voiced, s.silence = false, 0, 0, 0
	s.buf = s.buf[:0]
}

func frameRMS(frame []int16) float64 {
	var sum float64
	for _, v := range frame {
		f := float64(v)
		sum += f * f
	}
	return math.Sqrt(sum / float64(len(frame)))
}
