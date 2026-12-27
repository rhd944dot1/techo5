//go:build dot && cannoli && !brownie && !churro

package mic

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/privacy"
	"github.com/HuskerMinion/techo5/echod/internal/lib/alsa"
)

// The Echo Dot 5th gen's HiFi5 DSP as the capture (opt-in). Fire OS runs its echo canceller and beamformer
// there; Amazon's voice_dsp_card shows it as a sound card of its own. Its DSP_DEBUG_STREAM carries nine
// channels at 16 kHz in one clock: 0..2 the raw microphones, 3..4 the playback, 7 the finished output.
//
// The DSP and this daemon cannot both read the microphones: each uses UL9, which has one buffer address
// and one rate. So where the DSP runs, everything is taken from its stream: the microphones and the
// reference fill the usual frame, and the finished output is handed on as the mono channel (finisher).
//
// dsp_start_cannoli.go starts the DSP. From then until the next boot UL9 is not opened: on one unit,
// opening it after the DSP had run hung the whole device.
const (
	dspBypass = "/run/techo5/dsp-bypass" // while it exists, the daemon's own mix is used, to compare the two

	dspChannels = 9
	dspFinished = 7
	dspPeriod   = 256
	dspPeriods  = 125

	dspCmdInit   = 4 // {stream, format, channels, rate, periods, 0}
	dspCmdDeinit = 5 // {stream}
	dspCmdStart  = 6 // {stream}
	dspCmdStop   = 7 // {stream}
	dspCmdReset  = 8 // every stream, no payload
	dspMsgSize   = 4096
	dspSettle    = 200 * time.Millisecond // Fire OS waits up to this long for the DSP's answer
	dspReport    = 10 * time.Second
	dspLogEvery  = 60 // reports between two level lines in the log

	// How long the finished channel stays silent once a mute is lifted, in samples: the converter comes
	// back with a click near full scale. HoldLevel keeps the leveler's gain from following it; this keeps
	// the click itself from everything that listens.
	dspHush = 2 * Rate

	// The debug stream's own format number for S32.
	dspFormatS32 = 1
)

// dspMics is the frame's microphone for each of ours: Fire OS's order has the first two the other way
// round on both converters.
var dspMics = [Mics]int{1, 0, 2}

func boardGainHeld() bool { return dsp.started() }

type dspSetting struct {
	name  string
	value uint32
}

type dspEnum struct{ name, item string }

// The routes and converter settings of Fire OS's mixer_paths.xml for the DSP's input.
var (
	// The daemon's own routes, off: left on, the interconnect would add them to the DSP's.
	dspOff = []dspSetting{
		{"O26 I42 Switch", 0}, {"O27 I43 Switch", 0}, {"O28 I44 Switch", 0}, {"O29 I45 Switch", 0},
		{"O26 I45 Switch", 0}, {"O27 I44 Switch", 0}, {"O28 I43 Switch", 0}, {"O29 I42 Switch", 0},
		{"O30 I40 Switch", 0}, {"O31 I41 Switch", 0},
	}
	dspRoutes = []dspSetting{
		{"CM0_Bypass_Switch", 0},
		{"O29 I40 Switch", 1}, {"O30 I41 Switch", 1}, // the playback
		{"O42 I42 Switch", 1}, {"O43 I43 Switch", 1}, {"O44 I44 Switch", 1}, {"O45 I45 Switch", 1},
	}
	dspEnums = []dspEnum{
		{"VA_IN Mux", "UL9"}, {"VA_IN_IO Mux", "UL9_IO"},
		{"GASRC0 Input Mux", "Gasrc_4ch"}, {"GASRC0 Output Mux", "Gasrc_4ch"},
		{"GASRC1 Input Mux", "Gasrc_4ch"}, {"GASRC1 Output Mux", "Gasrc_4ch"},
	}
	dspTI = []dspSetting{
		{"ADC Reset A", 1},
		{"Ch1 Slot Offset A", 1}, {"Ch2 Slot Offset A", 0}, {"Ch3 Slot Offset A", 2}, {"Ch4 Slot Offset A", 3},
		{"Ch1 Gain A", 14}, {"Ch2 Gain A", 14}, {"Ch3 Gain A", 14}, {"Ch4 Gain A", 14},
		{"Ch1 Digital Capture Vol A", 201}, {"Ch2 Digital Capture Vol A", 201},
		{"Ch3 Digital Capture Vol A", 201}, {"Ch4 Digital Capture Vol A", 0},
		{"O26 I32 Switch", 1}, {"O27 I33 Switch", 1}, {"O28 I34 Switch", 1},
	}
	dspAKM = []dspSetting{
		{"AK5704 Pull-down Disable bits PSW0N", 1}, {"AK5704 Pull-down Disable bits PSW1N", 1},
		{"AK5704 Pull-down Disable bits PSW2N", 1},
		{"AK5704 MIC Amp Gain 1A", 1}, {"AK5704 MIC Amp Gain 1B", 1},
		{"AK5704 MIC Amp Gain 2A", 1}, {"AK5704 MIC Amp Gain 2B", 1},
		{"AK5704 Input Digital Volume 1A", 150}, {"AK5704 Input Digital Volume 1B", 150},
		{"AK5704 Input Digital Volume 2A", 150}, {"AK5704 Input Digital Volume 2B", 150},
		{"O26 I34 Switch", 1}, {"O27 I35 Switch", 1}, {"O28 I33 Switch", 1},
	}
	dspAKMEnums = []dspEnum{
		{"AK5704 Clock Mode Select", "MKCI PLL Mode"}, {"AK5704 SDTO Data Length", "32-bit Linear"},
		{"AK5704 TDM Mode Select", "TDM128"},
		{"AK5704 ADC1A Enable", "On"}, {"AK5704 ADC1B Enable", "On"},
		{"AK5704 ADC2A Enable", "On"}, {"AK5704 ADC2B Enable", "On"},
		{"AK5704 SDTO1 MUX", "ADC1"}, {"AK5704 SDTO2 MUX", "ADC2"},
	}
)

// dspGainDB is Fire OS's converter gain, as the daemon counts it: 14 dB on the TLV320ADC5140, 4.875 dB on
// the AK5704, which reads akmLouderDB higher at the same setting.
const dspGainDB = 14

// dspBoost brings the raw microphones up to where the daemon's own gain setting would have them, so its
// canceller, meters and sensors read as they do without the DSP. The finished channel gets the same, before
// it is narrowed to 16 bits: it comes about as loud as one microphone, and the leveler expects the gain in.
func dspBoost(db int) float32 { return float32(math.Pow(10, float64(db-dspGainDB)/20)) }

type dspCapture struct {
	card, stream int
	main, own    *alsa.Mixer // the speaker's card, the DSP's card
	channel      alsa.Control
	seq          uint32
	pcm          *alsa.Capture

	buf    []byte
	done   []int16
	bypass atomic.Bool
	muted  func() bool // whether the mute button holds the microphones; nil is never
	hush   int         // samples of silence left
	click  float64     // the loudest finished sample since the mute was lifted, before the boost
	meter  dspMeter
	open   bool
}

// dspStream finds the DSP's debug stream in /proc/asound/pcm: three after "NN-DD: DSP_ASR_STREAM".
func dspStream(pcms string) (card, device int, err error) {
	for _, l := range strings.Split(pcms, "\n") {
		if !strings.Contains(l, "DSP_ASR_STREAM") || !strings.Contains(l, "capture") {
			continue
		}
		if _, err := fmt.Sscanf(l, "%d-%d:", &card, &device); err != nil {
			return 0, 0, fmt.Errorf("mic: unreadable sound device %q", l)
		}
		return card, device + 3, nil
	}
	return 0, 0, errors.New("mic: the DSP's sound card is not there")
}

func openDSP() (capture, error) {
	dsp.reading.Store(true)
	b, err := os.ReadFile("/proc/asound/pcm")
	if err != nil {
		return nil, err
	}
	c := &dspCapture{seq: 0x3f0}
	if c.card, c.stream, err = dspStream(string(b)); err != nil {
		return nil, err
	}
	if c.main, err = alsa.OpenMixer(Card); err != nil {
		return nil, err
	}
	if c.own, err = alsa.OpenMixer(c.card); err != nil {
		_ = c.main.Close()
		return nil, err
	}
	if m, err := privacy.Microphone(); err != nil {
		slog.Warn("dsp: the mute cannot be read", "err", err)
	} else {
		c.muted = func() bool { on, err := m.Get(); return err == nil && on }
	}
	if err = c.begin(); err != nil {
		_ = c.release()
		return nil, err
	}
	// The playback comes in the microphones' own stream, as it does without the DSP.
	pairedHardRef.Store(true)
	slog.Info("dsp: capture open", "card", c.card, "device", c.stream, "ak5704", cannoliAKM())
	return c, nil
}

func (c *dspCapture) route() error {
	values, enums := dspTI, dspEnums
	if cannoliAKM() {
		values, enums = dspAKM, append(append([]dspEnum(nil), dspAKMEnums...), dspEnums...)
	}
	for _, e := range enums {
		if err := c.main.SetEnum(e.name, e.item); err != nil {
			return err
		}
	}
	for _, list := range [][]dspSetting{values, dspOff, dspRoutes} {
		for _, s := range list {
			ctl, err := c.main.Lookup(s.name)
			if err != nil {
				return err
			}
			if err := c.main.Set(ctl, s.value); err != nil {
				return err
			}
		}
	}
	return nil
}

// dspMessage is one block for the DSP: core, length, sequence, command, payload length, payload.
func dspMessage(cmd uint16, seq uint32, payload ...uint32) []byte {
	b := make([]byte, dspMsgSize)
	n := 4 * len(payload)
	binary.LittleEndian.PutUint32(b[4:], uint32(n+8))
	binary.LittleEndian.PutUint32(b[8:], seq)
	binary.LittleEndian.PutUint16(b[12:], cmd)
	binary.LittleEndian.PutUint16(b[14:], uint16(n))
	for i, v := range payload {
		binary.LittleEndian.PutUint32(b[16+4*i:], v)
	}
	return b
}

func (c *dspCapture) send(cmd uint16, payload ...uint32) error {
	err := c.own.WriteTLV(c.channel, dspMessage(cmd, c.seq, payload...))
	c.seq++
	time.Sleep(dspSettle)
	if err != nil {
		return fmt.Errorf("mic: DSP command %d: %w", cmd, err)
	}
	return nil
}

// begin sets the routes and starts the stream, in the order Fire OS's audio HAL does.
func (c *dspCapture) begin() error {
	state, err := c.own.Find("ADF_State")
	if err != nil {
		return err
	}
	if v, err := c.own.Get(state); err != nil || len(v) == 0 || v[0] != 1 {
		return fmt.Errorf("mic: the DSP is not ready (%v, %v)", v, err)
	}
	if c.channel, err = c.own.Find("DSP_Message_Channel"); err != nil {
		return err
	}
	if err := c.route(); err != nil {
		return err
	}
	if err := c.send(dspCmdReset); err != nil {
		return err
	}
	c.open = true
	if err := c.main.SetInt("MT8519_XA_CAPTURE_Enable", 1); err != nil {
		return err
	}
	id := uint32(c.stream)
	if err := c.send(dspCmdInit, id, dspFormatS32, dspChannels, Rate, dspPeriods, 0); err != nil {
		return err
	}
	c.pcm, err = alsa.OpenPrepared(c.card, c.stream, alsa.Config{Channels: dspChannels, Rate: Rate,
		Format: alsa.FormatS32_LE, Bits: 32, PeriodSize: dspPeriod, Periods: dspPeriods})
	if err != nil {
		return err
	}
	if err := c.send(dspCmdStart, id); err != nil {
		return err
	}
	return c.pcm.Start()
}

// end takes the stream down in the reverse order. Every step is tried: a DSP left running a stream nobody
// reads is worse than a second error.
func (c *dspCapture) end() error {
	if !c.open {
		return nil
	}
	c.open = false
	id := uint32(c.stream)
	errs := []error{c.send(dspCmdStop, id)}
	if c.pcm != nil {
		errs = append(errs, c.pcm.Close())
		c.pcm = nil
	}
	return errors.Join(append(errs, c.send(dspCmdDeinit, id), c.main.SetInt("MT8519_XA_CAPTURE_Enable", 0))...)
}

// Read fills buf with whole 16 kHz frames in the usual layout and keeps the finished channel beside it.
func (c *dspCapture) Read(buf []byte) (int, error) {
	const frameBytes = Channels * Bits / 8
	frames := len(buf) / frameBytes
	if frames == 0 {
		return 0, fmt.Errorf("mic: buffer smaller than one frame (%d bytes)", frameBytes)
	}
	need := frames * dspChannels * 4
	if len(c.buf) < need {
		c.buf = make([]byte, need)
	}
	if err := readFull(c.pcm, c.buf[:need]); err != nil {
		if !errors.Is(err, alsa.ErrOverrun) {
			return 0, err
		}
		if err := errors.Join(c.end(), c.begin()); err != nil {
			return 0, fmt.Errorf("mic: starting the DSP's stream over: %w", err)
		}
		return 0, alsa.ErrOverrun
	}
	c.convert(buf[:frames*frameBytes], c.buf[:need])
	c.settle()
	if c.meter.due(time.Now()) {
		c.tick()
	}
	return frames * frameBytes, nil
}

// convert spreads the DSP's nine channels over the usual frame and the finished channel.
func (c *dspCapture) convert(out, in []byte) {
	const step = dspChannels * 4
	const frameBytes = Channels * Bits / 8
	frames := len(out) / frameBytes
	if cap(c.done) < frames {
		c.done = make([]int16, frames)
	}
	c.done = c.done[:frames]
	boost := dspBoost(config.Get().Microphone.Gain)
	for f := range frames {
		src := in[f*step : (f+1)*step]
		sample := func(ch int) float32 {
			return float32(int32(binary.LittleEndian.Uint32(src[4*ch:]))) / (1 << 31)
		}
		dst := out[f*frameBytes:]
		for ch, from := range dspMics {
			y := sample(from)
			c.meter.raw += float64(y) * float64(y)
			putS24(dst[3*ch:], y*boost)
		}
		l, r := sample(3), sample(4)
		c.meter.ref += float64(l) * float64(l)
		putS24(dst[3*RefFirst:], (l+r)/2)
		putS24(dst[3*(RefFirst+1):], r)
		done := sample(dspFinished)
		c.meter.done += float64(done) * float64(done)
		c.click = max(c.click, math.Abs(float64(done)))
		c.done[f] = int16(min(max(math.Round(float64(done*boost)*(1<<15)), math.MinInt16), math.MaxInt16))
	}
	c.meter.frames += frames
}

// settle silences the finished channel under a mute and for dspHush after it.
func (c *dspCapture) settle() {
	if c.muted != nil && c.muted() {
		c.hush, c.click = dspHush, 0
		clear(c.done)
		return
	}
	if c.hush <= 0 {
		return
	}
	c.hush -= len(c.done)
	clear(c.done)
	if c.hush <= 0 {
		slog.Info("dsp: microphones back after a mute", "peak_dbfs", math.Round(200*math.Log10(c.click+1e-9))/10)
	}
}

// Finished is the DSP's output for the frames last read.
func (c *dspCapture) Finished() []int16 {
	if c.bypass.Load() {
		return nil
	}
	return c.done
}

// tick runs every dspReport: the watch, the bypass file and now and then the levels.
func (c *dspCapture) tick() {
	alive, line := c.meter.take()
	if alive {
		dsp.sound.Add(1)
	} else {
		slog.Warn("dsp: microphones live but the finished channel is empty")
	}
	_, err := os.Stat(dspBypass)
	if was := c.bypass.Swap(err == nil); was != (err == nil) {
		slog.Info("dsp: bypass", "on", err == nil)
	}
	if line != nil {
		slog.Info("dsp: levels", line...)
	}
}

func (c *dspCapture) Close() error {
	dsp.reading.Store(false)
	return c.release()
}

func (c *dspCapture) release() error {
	err := c.end()
	return errors.Join(err, c.own.Close(), c.main.Close())
}

// dspMeter sums the squares between two ticks.
type dspMeter struct {
	raw, ref, done float64
	frames, ticks  int
	next           time.Time
}

func (m *dspMeter) due(now time.Time) bool {
	if m.next.IsZero() {
		m.next = now.Add(dspReport)
	}
	if now.Before(m.next) {
		return false
	}
	m.next = now.Add(dspReport)
	return true
}

// take is whether the DSP is giving sound: a finished channel of nothing but zeros is only right while
// the microphones are zeros too, which is what the mute button makes them.
func (m *dspMeter) take() (alive bool, line []any) {
	alive = m.done > 0 || m.raw == 0
	if m.ticks%dspLogEvery == 0 {
		db := func(sum float64, n int) float64 {
			return math.Round(100*math.Log10(sum/float64(max(n, 1))+1e-15)) / 10
		}
		line = []any{"raw_dbfs", db(m.raw, m.frames*Mics), "ref_dbfs", db(m.ref, m.frames), "finished_dbfs", db(m.done, m.frames)}
	}
	m.raw, m.ref, m.done, m.frames = 0, 0, 0, 0
	m.ticks++
	return alive, line
}
