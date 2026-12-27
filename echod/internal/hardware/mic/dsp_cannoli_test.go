//go:build dot && cannoli && !brownie && !churro

package mic

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/lib/audio"
)

func TestDSPStream(t *testing.T) {
	pcms := "00-09: UL9 Capture (*) :  : capture 1\n01-00: DSP_ASR_STREAM (*) :  : capture 1\n01-03: DSP_DEBUG_STREAM (*) :  : capture 1\n"
	if card, dev, err := dspStream(pcms); err != nil || card != 1 || dev != 3 {
		t.Fatalf("got card %d device %d (%v), want 1 3", card, dev, err)
	}
	if _, _, err := dspStream("00-09: UL9 Capture (*) :  : capture 1\n"); err == nil {
		t.Fatal("found a DSP on a unit without one")
	}
}

func TestDSPMessage(t *testing.T) {
	b := dspMessage(dspCmdInit, 0x3f1, 3, 1, 9, 16000, 125, 0)
	u32 := func(o int) uint32 { return binary.LittleEndian.Uint32(b[o:]) }
	if len(b) != dspMsgSize || u32(0) != 0 || u32(4) != 32 || u32(8) != 0x3f1 || b[12] != 4 || b[14] != 24 || u32(16) != 3 || u32(28) != 16000 {
		t.Fatalf("wrong block % x", b[:44])
	}
}

// dspFrames is n frames with a different level on each of the nine channels.
func dspFrames(n int) []byte {
	b := make([]byte, n*dspChannels*4)
	for f := range n {
		for ch := range dspChannels {
			binary.LittleEndian.PutUint32(b[(f*dspChannels+ch)*4:], uint32(int32((ch+1)<<20)))
		}
	}
	return b
}

func TestDSPConvert(t *testing.T) {
	c := &dspCapture{}
	out := make([]byte, FrameSamples*Channels*Bits/8)
	c.convert(out, dspFrames(FrameSamples))
	at := func(ch int) float64 { return float64(audio.DecodeS24LE3(out[3*ch:3*ch+3])) / (1 << 23) }
	in := func(ch int) float64 { return float64(int32((ch+1)<<20)) / (1 << 31) }
	boost := float64(dspBoost(20))
	for ch, want := range []float64{in(1) * boost, in(0) * boost, in(2) * boost, (in(3) + in(4)) / 2, in(4)} {
		if math.Abs(at(ch)-want) > 1e-5 {
			t.Errorf("channel %d is %g, want %g", ch, at(ch), want)
		}
	}
	if got := c.Finished(); len(got) != FrameSamples || got[0] != int16(math.Round(in(7)*boost*(1<<15))) {
		t.Errorf("finished channel is %v...", got[:1])
	}
	c.bypass.Store(true)
	if c.Finished() != nil {
		t.Error("bypassed, but the finished channel is handed on")
	}
}

// A click as the mute is lifted reaches nobody, and the microphones are back after dspHush.
func TestDSPUnmuteClick(t *testing.T) {
	muted := true
	c := &dspCapture{muted: func() bool { return muted }}
	out := make([]byte, FrameSamples*Channels*Bits/8)
	block := func() int16 {
		c.convert(out, dspFrames(FrameSamples))
		c.settle()
		return c.done[FrameSamples-1]
	}
	if block() != 0 {
		t.Fatal("sound under a mute")
	}
	muted = false
	for n := 0; n < dspHush; n += FrameSamples {
		if block() != 0 {
			t.Fatalf("sound %d samples after the mute", n)
		}
	}
	if block() == 0 {
		t.Fatal("still silent after the wait")
	}
}

type fakeDone struct{ done []int16 }

func (f fakeDone) Read([]byte) (int, error) { return 0, errors.New("unused") }
func (f fakeDone) Close() error             { return nil }
func (f fakeDone) Finished() []int16        { return f.done }

// What listeners get is the finished channel, and silence under a mute, whatever the DSP still holds.
func TestFinishedIsHeardAndMuted(t *testing.T) {
	done := make([]int16, FrameSamples)
	for i := range done {
		done[i] = 1234
	}
	s := New()
	s.SetLeveling(false)
	s.pcm = fakeDone{done}
	ch, stop := s.Listen("test")
	defer stop()
	raw := make([]byte, FrameSamples*Channels*Bits/8)
	s.broadcastWithCut(raw, false)
	if f := <-ch; f[0] != 1234 {
		t.Errorf("heard %d, want the finished channel", f[0])
	}
	s.broadcastWithCut(raw, true)
	for _, v := range <-ch {
		if v != 0 {
			t.Fatal("a muted microphone handed on sound")
		}
	}
}

// With the beam as the mix, a turn hears a stream of its own from the center microphone. Under the DSP it is
// the finished channel as well, and the center microphone again while the DSP is bypassed.
func TestFinishedIsHeardByATurn(t *testing.T) {
	done := make([]int16, FrameSamples)
	for i := range done {
		done[i] = 1234
	}
	s := beamSource(t)
	s.SetLeveling(false)
	s.pcm = fakeDone{done}
	ch, _, stop := s.ListenCommandHistory("turn", 0)
	defer stop()
	s.broadcastWithCut(tonesFrame(0, false), false)
	if f := <-ch; f[0] != 1234 || f[FrameSamples-1] != 1234 {
		t.Errorf("a turn heard %d, want the finished channel", f[0])
	}
	s.pcm = fakeDone{nil}
	s.broadcastWithCut(tonesFrame(1, false), false)
	if f := <-ch; f[FrameSamples-1] == 1234 {
		t.Error("bypassed, but a turn still hears the finished channel")
	}
}

func TestDSPMeter(t *testing.T) {
	var m dspMeter
	now := time.Now()
	if m.due(now) || !m.due(now.Add(dspReport)) {
		t.Error("due at the wrong time")
	}
	m.raw, m.done, m.frames = 1, 0, 10
	if alive, line := m.take(); alive || line == nil {
		t.Error("live microphones with an empty finished channel passed as healthy")
	}
	if alive, line := m.take(); !alive || line != nil {
		t.Error("muted microphones passed as a fault")
	}
}
