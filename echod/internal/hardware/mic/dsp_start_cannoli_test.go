//go:build dot && cannoli && !brownie && !churro

package mic

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testRelease = "5.4.86-test"

// dspRig is a unit in a temporary folder: its Fire OS, its store, and what was done to it.
type dspRig struct {
	c        *dspControl
	h        dspHost
	system   string
	loaded   []string
	enabled  int
	reboots  int
	mounts   int
	loadErr  error
	startErr error
	noCard   bool
}

func newDSPRig(t *testing.T) *dspRig {
	t.Helper()
	d := t.TempDir()
	r := &dspRig{system: filepath.Join(d, "system")}
	put := func(p, s string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range dspModules {
		put(filepath.Join(r.system, "vendor/lib/modules", m), "ELF"+m+"\x00vermagic="+testRelease+" SMP preempt\x00")
	}
	put(filepath.Join(r.system, "vendor/firmware", dspFirmware), "firmware")
	put(filepath.Join(d, "run/slot"), "a\n")
	put(filepath.Join(d, "slots/a.state"), "good\n")
	r.h = dspHost{
		dir: filepath.Join(d, "store/dsp"), run: filepath.Join(d, "run"), slots: filepath.Join(d, "slots"),
		release: func() string { return testRelease },
		wanted:  func() bool { return true },
		fireOS:  func(use func(string) error) error { r.mounts++; return use(r.system) },
		visible: func(p string) bool { return exists(p) },
		load:    func(m string) error { r.loaded = append(r.loaded, filepath.Base(m)); return r.loadErr },
		card:    func() bool { return !r.noCard },
		enable:  func(string) (bool, error) { r.enabled++; return true, r.startErr },
		reboot:  func() error { r.reboots++; return nil },
		sync:    func() {},
		sleep: func(d time.Duration) {
			if d == dspWatchEvery {
				select {} // the tests look for themselves (check)
			}
		},
	}
	r.daemon()
	return r
}

// daemon is a daemon started anew; boot is the device started anew.
func (r *dspRig) daemon() { r.c = &dspControl{h: r.h} }
func (r *dspRig) boot() {
	_ = os.Remove(filepath.Join(r.h.run, "dsp"))
	_ = os.Remove(filepath.Join(r.h.run, "dsp-starts"))
	r.daemon()
}

func (r *dspRig) want(t *testing.T, use bool, tries, reboots int, off string) {
	t.Helper()
	got, note := r.c.decide()
	if got != use {
		t.Errorf("used %v (%q), want %v", got, note, use)
	}
	if n := readCount(filepath.Join(r.h.dir, dspTries)); n != tries {
		t.Errorf("%d tries on the flash, want %d", n, tries)
	}
	if r.reboots != reboots {
		t.Errorf("%d restarts, want %d", r.reboots, reboots)
	}
	if o := r.c.off(); (off == "") != (o == "") || !strings.Contains(o, off) {
		t.Errorf("off is %q, want %q", o, off)
	}
}

func TestDSPStartsAndSettles(t *testing.T) {
	r := newDSPRig(t)
	r.want(t, true, 1, 0, "")
	if len(r.loaded) != 2 || r.loaded[0] != dspModules[0] || r.enabled != 1 || !r.c.started() {
		t.Fatalf("loaded %v, enabled %d times, started %v", r.loaded, r.enabled, r.c.started())
	}
	var w dspWatch
	r.c.reading.Store(true)
	for range dspWatchCount {
		r.c.sound.Add(1)
		if r.c.check(&w) {
			t.Fatal("given up with sound coming in")
		}
	}
	if exists(filepath.Join(r.h.dir, dspTries)) {
		t.Error("healthy, but the try still counts")
	}
	r.boot()
	r.want(t, true, 1, 0, "")
	if r.mounts != 1 {
		t.Errorf("Fire OS mounted %d times, want once", r.mounts)
	}
}

func TestDSPNotWanted(t *testing.T) {
	r := newDSPRig(t)
	r.h.wanted = func() bool { return false }
	r.daemon()
	r.want(t, false, 0, 0, "")
	if r.mounts != 0 || len(r.loaded) != 0 {
		t.Error("something was done with the switch off")
	}
}

// Up to "ADSP Enable" a failure leaves the daemon with its own capture, and does not count as a try.
func TestDSPFailsBeforeTheStart(t *testing.T) {
	for name, breakIt := range map[string]func(*dspRig){
		"no Fire OS":       func(r *dspRig) { r.h.fireOS = func(func(string) error) error { return errNoFireOS } },
		"file missing":     func(r *dspRig) { _ = os.Remove(filepath.Join(r.system, "vendor/firmware", dspFirmware)) },
		"another kernel":   func(r *dspRig) { r.h.release = func() string { return "6.18.0" } },
		"firmware unseen":  func(r *dspRig) { r.h.visible = func(string) bool { return false } },
		"module refused":   func(r *dspRig) { r.loadErr = errors.New("exec format error") },
		"no sound card":    func(r *dspRig) { r.noCard = true },
		"mixer unreadable": func(r *dspRig) { r.h.enable = func(string) (bool, error) { return false, errors.New("no control") } },
	} {
		t.Run(name, func(t *testing.T) {
			r := newDSPRig(t)
			breakIt(r)
			r.daemon()
			r.want(t, false, 0, 0, "")
			if r.c.started() || r.enabled != 0 {
				t.Error("the DSP counts as started")
			}
		})
	}
}

// After it, UL9 is out of reach until the next boot: the DSP is turned off and the device restarted.
func TestDSPFailsAfterTheStart(t *testing.T) {
	r := newDSPRig(t)
	r.startErr = errors.New("not ready")
	r.want(t, true, 0, 1, "not ready")
	r.boot()
	r.want(t, false, 0, 1, "not ready")
}

// A start that hangs the kernel writes nothing more: the third boot leaves the DSP alone.
func TestDSPHangsTwice(t *testing.T) {
	r := newDSPRig(t)
	r.want(t, true, 1, 0, "")
	r.boot()
	r.want(t, true, 2, 0, "")
	r.boot()
	r.want(t, false, 2, 0, "2 restarts in a row")
	if r.enabled != 2 {
		t.Errorf("started %d times, want 2", r.enabled)
	}
}

func TestDSPWaitsForATrial(t *testing.T) {
	r := newDSPRig(t)
	if err := os.WriteFile(filepath.Join(r.h.slots, "a.state"), []byte("trial 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.want(t, false, 0, 0, "")
}

// A daemon that comes back in the same boot uses the running DSP, until it has come back too often.
func TestDSPDaemonComesBack(t *testing.T) {
	r := newDSPRig(t)
	r.want(t, true, 1, 0, "")
	for range dspMaxStarts - 1 {
		r.daemon()
		r.want(t, true, 1, 0, "")
	}
	r.daemon()
	r.want(t, true, 0, 1, "kept stopping")
	if r.enabled != 1 {
		t.Errorf("started %d times, want once", r.enabled)
	}
}

func TestDSPGoesSilent(t *testing.T) {
	r := newDSPRig(t)
	r.want(t, true, 1, 0, "")
	var w dspWatch
	for range 3 * dspWatchCount {
		if r.c.check(&w) {
			t.Fatal("given up while nobody held the capture")
		}
	}
	r.c.reading.Store(true)
	for i := range dspWatchCount {
		if gone := r.c.check(&w); gone != (i == dspWatchCount-1) {
			t.Fatalf("check %d: given up %v", i, gone)
		}
	}
	if r.reboots != 1 || !strings.Contains(r.c.off(), "no sound") {
		t.Errorf("%d restarts, off %q", r.reboots, r.c.off())
	}
}

// Without the note on the flash a restart would only lead back here.
func TestDSPNoRestartWithoutTheNote(t *testing.T) {
	r := newDSPRig(t)
	r.want(t, true, 1, 0, "")
	if err := os.Mkdir(filepath.Join(r.h.dir, dspOffFile+".new"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.c.giveUp("a fault")
	if r.reboots != 0 {
		t.Error("restarted without having turned the DSP off")
	}
}

func TestDSPDamagedCopyIsFetchedAgain(t *testing.T) {
	r := newDSPRig(t)
	if err := r.c.adopt(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.h.dir, dspFirmware), []byte("firmwar"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r.c.adopted() == nil {
		t.Fatal("a damaged firmware passed")
	}
	if err := r.c.adopt(); err != nil || r.c.adopted() != nil || r.mounts != 2 {
		t.Errorf("adopt: %v, then %v, after %d mounts", err, r.c.adopted(), r.mounts)
	}
}

func TestDSPStatus(t *testing.T) {
	r := newDSPRig(t)
	for _, s := range []struct {
		do   func()
		want string
	}{
		{func() {}, "On after a restart"},
		{func() { r.c.prepare() }, "Running"},
		{func() { _ = r.c.write(dspOffFile, "a fault") }, "Running, off after a restart"},
		{r.boot, "Turned itself off: a fault"},
	} {
		s.do()
		if got := r.c.statusLocked(); got != s.want {
			t.Errorf("status %q, want %q", got, s.want)
		}
	}
}
