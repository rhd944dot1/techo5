//go:build dot && cannoli && !brownie && !churro

package mic

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/lib/alsa"
	"github.com/HuskerMinion/techo5/echod/internal/lib/bootreason"
)

// Starting the Echo Dot 5th gen's DSP, and giving it up when it does not work (docs/dot5-dsp.md).
//
// The DSP needs three files of Amazon's: two kernel modules and its firmware. They are copied from the
// unit's own Fire OS (system_a) into the store, and never come with TECHO5.
//
// The step that matters is "ADSP Enable". Up to it a failure costs nothing and the daemon reads the
// microphones itself, as without the DSP. From it on, UL9 is not to be opened again in this boot
// (dsp_cannoli.go), so the only way back is a restart with the DSP turned off: giveUp.
const (
	dspFirmware  = "dsp_cancheese.bin"
	dspSums      = "SHA256SUMS"
	dspTries     = "tries" // boots in a row that started the DSP and have not been healthy yet
	dspOffFile   = "off"   // why the DSP was turned off; there until the switch is turned on again
	dspMaxTries  = 2
	dspMaxStarts = 5 // daemon starts in one boot without a healthy stretch between them
	dspMaxFile   = 8 << 20

	dspReady      = 20 * time.Second
	dspWatchEvery = 20 * time.Second
	dspWatchCount = 6 // checks in a row: two minutes of sound is healthy, two without is a fault
)

// dspModules in the order they load.
var dspModules = []string{"acs_audio_client.ko", "voice_dsp_card.ko"}

func dspFiles() []string { return append(append([]string(nil), dspModules...), dspFirmware) }

// errNoFireOS is a unit whose Fire OS is gone or cannot be read.
var errNoFireOS = errors.New("no Fire OS on this unit to copy the DSP's files from")

// dspHost is everything outside the daemon the DSP's start touches; tests replace it.
type dspHost struct {
	dir     string // the copied files, and tries and off
	run     string // /run/techo5
	slots   string
	release func() string
	wanted  func() bool                                // the setting
	fireOS  func(use func(system string) error) error  // mounts Fire OS's /system for the call
	visible func(path string) bool                     // whether the kernel's own threads see the file
	load    func(module string) error                  // loads one kernel module
	card    func() bool                                // whether the modules' sound card is there
	enable  func(dir string) (touched bool, err error) // starts the DSP with its firmware in dir
	reboot  func() error
	sync    func()
	sleep   func(time.Duration)
}

var dspSystem = dspHost{
	dir: "/store/techo5/dsp", run: "/run/techo5", slots: "/store/techo5/slots",
	release: kernelRelease,
	wanted:  func() bool { return config.Get().Microphone.DSP },
	fireOS:  withFireOS,
	visible: func(p string) bool { st, err := os.Stat("/proc/2/root" + p); return err == nil && st.Size() > 0 },
	load:    loadModule,
	card: func() bool {
		b, _ := os.ReadFile("/proc/asound/pcm")
		_, _, err := dspStream(string(b))
		return err == nil
	},
	enable: enableDSP,
	reboot: func() error { return bootreason.Reboot(bootreason.Recovery) },
	sync:   syscall.Sync,
	sleep:  time.Sleep,
}

// dspControl decides once per daemon whether the DSP is the capture, starts it, and watches it.
type dspControl struct {
	h dspHost

	mu      sync.Mutex
	decided bool
	copying bool
	note    string // why the DSP is not in use although it is wanted
	tell    func(string)

	reading atomic.Bool   // the capture is held or being opened: silence counts
	sound   atomic.Uint64 // grows while the DSP gives sound
}

var dsp = &dspControl{h: dspSystem}

func (c *dspControl) flag() string { return filepath.Join(c.h.run, "dsp") }

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// started is whether the DSP was started, or its start was begun, in this boot.
func (c *dspControl) started() bool { return exists(c.flag()) }

// off is why the DSP was given up, or "".
func (c *dspControl) off() string {
	b, _ := os.ReadFile(filepath.Join(c.h.dir, dspOffFile))
	return strings.TrimSpace(string(b))
}

func readCount(p string) int {
	b, _ := os.ReadFile(p)
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// prepareDSP starts the DSP before the daemon first opens its capture, where it is wanted.
func prepareDSP() { dsp.prepare() }

func (c *dspControl) prepare() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.decided {
		return
	}
	c.decided = true
	use, note := c.decide()
	if c.note = note; note != "" {
		slog.Warn("dsp: not used", "why", note)
	}
	if use {
		go c.watch()
	}
	c.changedLocked()
}

func (c *dspControl) decide() (use bool, note string) {
	starts := filepath.Join(c.h.run, "dsp-starts")
	if c.started() {
		// The daemon came back in the same boot: the DSP still runs, and only its stream is opened anew.
		n := readCount(starts) + 1
		_ = os.WriteFile(starts, []byte(strconv.Itoa(n)), 0o600)
		if n >= dspMaxStarts {
			c.giveUp("the daemon kept stopping with the DSP running")
		}
		return true, ""
	}
	if !c.h.wanted() || c.off() != "" {
		return false, ""
	}
	// A slot on trial has to show that the update works, not whether the DSP does.
	if b, err := os.ReadFile(filepath.Join(c.h.run, "slot")); err == nil {
		st, _ := os.ReadFile(filepath.Join(c.h.slots, strings.TrimSpace(string(b))+".state"))
		if strings.HasPrefix(string(st), "trial") {
			return false, "waiting for the update to settle; used after the next restart"
		}
	}
	if err := c.adopt(); err != nil {
		return false, err.Error()
	}
	if !c.h.visible(filepath.Join(c.h.dir, dspFirmware)) {
		return false, "the kernel cannot see the DSP's firmware"
	}
	tries := filepath.Join(c.h.dir, dspTries)
	n := readCount(tries)
	if n >= dspMaxTries {
		why := fmt.Sprintf("%d restarts in a row did not get it working", n)
		if err := c.write(dspOffFile, why); err != nil {
			slog.Error("dsp: saving that it is off failed", "err", err)
		}
		return false, ""
	}
	// Written and on the flash before anything is loaded: a kernel that hangs leaves no other trace.
	if err := c.write(dspTries, strconv.Itoa(n+1)); err != nil {
		return false, fmt.Sprintf("the store cannot be written: %v", err)
	}
	if err := c.start(); err != nil {
		if !c.started() {
			_ = os.Remove(tries)
			return false, err.Error()
		}
		c.giveUp(err.Error())
	}
	return true, ""
}

// start loads the modules and starts the DSP. The flag goes up just before the step without a way back.
func (c *dspControl) start() error {
	slog.Info("dsp: starting")
	for _, m := range dspModules {
		if err := c.h.load(filepath.Join(c.h.dir, m)); err != nil {
			return fmt.Errorf("loading %s: %w", m, err)
		}
		c.h.sleep(time.Second)
	}
	for i := 0; !c.h.card(); i++ {
		if i == 5 {
			return errors.New("the DSP's sound card did not appear")
		}
		c.h.sleep(time.Second)
	}
	if err := os.WriteFile(c.flag(), nil, 0o600); err != nil {
		return err
	}
	touched, err := c.h.enable(c.h.dir)
	if err != nil && !touched {
		_ = os.Remove(c.flag())
	}
	return err
}

// giveUp turns the DSP off for good and restarts into the daemon's own capture. Without the note on the
// flash there is no restart: it would come back to the same fault, over and over.
func (c *dspControl) giveUp(why string) {
	slog.Error("dsp: giving up, restarting without it", "why", why)
	if err := c.write(dspOffFile, why); err != nil {
		slog.Error("dsp: not restarting, saving that it is off failed", "err", err)
		return
	}
	_ = os.Remove(filepath.Join(c.h.dir, dspTries))
	if err := c.h.reboot(); err != nil {
		slog.Error("dsp: the restart failed", "err", err)
	}
}

// write puts one small file in the DSP's folder, whole or not at all.
func (c *dspControl) write(name, text string) error {
	if err := os.MkdirAll(c.h.dir, 0o700); err != nil {
		return err
	}
	p := filepath.Join(c.h.dir, name)
	if err := os.WriteFile(p+".new", []byte(text+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Rename(p+".new", p); err != nil {
		return err
	}
	c.h.sync()
	return nil
}

// watch counts the DSP healthy after two minutes of sound, and gives it up after two without.
func (c *dspControl) watch() {
	var w dspWatch
	for {
		c.h.sleep(dspWatchEvery)
		if c.check(&w) {
			return
		}
	}
}

type dspWatch struct {
	seen         uint64
	good, silent int
}

// check is one look; true once the DSP was given up.
func (c *dspControl) check(w *dspWatch) bool {
	if n := c.sound.Load(); n != w.seen {
		w.seen, w.silent = n, 0
		if w.good++; w.good == dspWatchCount {
			_ = os.Remove(filepath.Join(c.h.dir, dspTries))
			_ = os.Remove(filepath.Join(c.h.run, "dsp-starts"))
			slog.Info("dsp: healthy")
		}
		return false
	}
	if !c.reading.Load() {
		return false
	}
	w.good = 0
	if w.silent++; w.silent < dspWatchCount {
		slog.Warn("dsp: no sound", "checks", w.silent)
		return false
	}
	c.giveUp("no sound from the DSP for two minutes")
	return true
}

// adopt makes sure the three files are in the store, whole and for this kernel.
func (c *dspControl) adopt() error {
	if c.adopted() == nil {
		return nil
	}
	tmp := c.h.dir + ".new"
	defer os.RemoveAll(tmp)
	err := c.h.fireOS(func(system string) error {
		if err := os.RemoveAll(tmp); err != nil {
			return err
		}
		if err := os.MkdirAll(tmp, 0o700); err != nil {
			return err
		}
		var sums strings.Builder
		for _, name := range dspFiles() {
			from := filepath.Join(system, "vendor/lib/modules", name)
			if name == dspFirmware {
				from = filepath.Join(system, "vendor/firmware", name)
			}
			sum, err := copyWhole(filepath.Join(tmp, name), from)
			if err != nil {
				return fmt.Errorf("copying %s from Fire OS: %w", name, err)
			}
			fmt.Fprintf(&sums, "%s  %s\n", sum, name)
		}
		return os.WriteFile(filepath.Join(tmp, dspSums), []byte(sums.String()), 0o600)
	})
	if err != nil {
		return err
	}
	if err := checkDSPFiles(tmp, c.h.release()); err != nil {
		return err
	}
	if err := os.MkdirAll(c.h.dir, 0o700); err != nil {
		return err
	}
	// The sums last: files without them are copied again.
	for _, name := range append(dspFiles(), dspSums) {
		if err := os.Rename(filepath.Join(tmp, name), filepath.Join(c.h.dir, name)); err != nil {
			return err
		}
	}
	c.h.sync()
	slog.Info("dsp: files copied from this unit's Fire OS")
	return nil
}

func (c *dspControl) adopted() error { return checkDSPFiles(c.h.dir, c.h.release()) }

// checkDSPFiles holds the files to their sums and the modules to the running kernel.
func checkDSPFiles(dir, release string) error {
	b, err := os.ReadFile(filepath.Join(dir, dspSums))
	if err != nil {
		return err
	}
	for _, name := range dspFiles() {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		if !strings.Contains(string(b), hex.EncodeToString(sum[:])+"  "+name+"\n") {
			return fmt.Errorf("%s is damaged", name)
		}
		if name == dspFirmware {
			continue
		}
		if built := vermagic(data); built != release {
			return fmt.Errorf("Fire OS's %s is for kernel %q, this is %q", name, built, release)
		}
	}
	return nil
}

// vermagic is the kernel release a module was built for.
func vermagic(module []byte) string {
	_, rest, ok := bytes.Cut(module, []byte("\x00vermagic="))
	if !ok {
		return ""
	}
	rest, _, _ = bytes.Cut(rest, []byte{0})
	release, _, _ := strings.Cut(string(rest), " ")
	return release
}

func copyWhole(to, from string) (sum string, err error) {
	src, err := os.Open(from)
	if err != nil {
		return "", err
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() || st.Size() == 0 || st.Size() > dspMaxFile {
		return "", fmt.Errorf("not a file of a size it could have (%d bytes)", st.Size())
	}
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(dst, h), src)
	err = errors.Join(err, dst.Sync(), dst.Close())
	return hex.EncodeToString(h.Sum(nil)), err
}

func kernelRelease() string {
	b, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	return strings.TrimSpace(string(b))
}

func loadModule(p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := unix.FinitModule(int(f.Fd()), "", 0); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	return nil
}

// enableDSP starts the DSP. The driver asks the kernel for the firmware as "ADSP Enable" is set, and the
// folder it is looked for in points here for just that long; touched is whether it got that far.
func enableDSP(dir string) (touched bool, err error) {
	m, err := alsa.OpenMixer(Card)
	if err != nil {
		return false, err
	}
	defer m.Close()
	now, err := m.GetEnum("ADSP Enable")
	if err != nil {
		return false, err
	}
	if now != "Stop" {
		return true, fmt.Errorf("the DSP is already on (%s)", now)
	}
	const param = "/sys/module/firmware_class/parameters/path"
	was, err := os.ReadFile(param)
	if err != nil {
		return false, err
	}
	if err := os.WriteFile(param, []byte(dir), 0o644); err != nil {
		return false, err
	}
	defer func() {
		if e := os.WriteFile(param, bytes.TrimSpace(was), 0o644); e != nil {
			slog.Error("dsp: the firmware folder was not put back", "err", e)
		}
	}()
	if err := m.SetEnum("ADSP Enable", "ADF"); err != nil {
		return true, err
	}
	from := time.Now()
	for time.Since(from) < dspReady {
		if dspIsReady() {
			slog.Info("dsp: ready", "after", time.Since(from).Round(100*time.Millisecond))
			return true, nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return true, fmt.Errorf("the DSP was not ready after %v", dspReady)
}

func dspIsReady() bool {
	b, err := os.ReadFile("/proc/asound/pcm")
	if err != nil {
		return false
	}
	card, _, err := dspStream(string(b))
	if err != nil {
		return false
	}
	m, err := alsa.OpenMixer(card)
	if err != nil {
		return false
	}
	defer m.Close()
	state, err := m.Find("ADF_State")
	if err != nil {
		return false
	}
	v, err := m.Get(state)
	return err == nil && len(v) > 0 && v[0] == 1
}

// withFireOS mounts slot A's Fire OS read-only for the length of use, as techo5-vendor-wake-adopt does and
// under its lock: both put a block device over the same volume.
func withFireOS(use func(system string) error) (err error) {
	const store, mnt = "/store/techo5", "/run/techo5/dsp-system"
	// A unit converted to TECHO5 only has its own slot in system_a.
	mounts, _ := os.ReadFile("/proc/mounts")
	if exists(filepath.Join(store, "slot-volumes")) || strings.Contains("\n"+string(mounts), "\nubi0:system_a ") {
		return errNoFireOS
	}
	lock, err := os.OpenFile("/run/techo5/vw-adopt.lock", os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("Fire OS is being read for the wake word engine; try again in a minute")
	}

	vol := ""
	names, _ := filepath.Glob("/sys/class/ubi/ubi*_*/name")
	for _, n := range names {
		if b, _ := os.ReadFile(n); strings.TrimSpace(string(b)) == "system_a" {
			vol = filepath.Base(filepath.Dir(n))
		}
	}
	if vol == "" {
		return errNoFireOS
	}
	blk := "ubiblock" + strings.TrimPrefix(vol, "ubi")
	if !exists("/sys/block/" + blk) {
		const tool = "/usr/local/bin/ubiblock"
		if out, err := exec.Command(tool, "create", "/dev/"+vol).CombinedOutput(); err != nil {
			return fmt.Errorf("%w (%s)", errNoFireOS, bytes.TrimSpace(out))
		}
		defer func() { _ = exec.Command(tool, "remove", "/dev/"+vol).Run() }()
	}
	for i := 0; !exists("/dev/"+blk) && i < 50; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if err := os.MkdirAll(mnt, 0o700); err != nil {
		return err
	}
	defer os.Remove(mnt)
	flags := uintptr(syscall.MS_RDONLY | syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_NOEXEC)
	if err := syscall.Mount("/dev/"+blk, mnt, "squashfs", flags, ""); err != nil {
		return fmt.Errorf("%w (%v)", errNoFireOS, err)
	}
	defer func() { err = errors.Join(err, syscall.Unmount(mnt, 0)) }()
	return use(filepath.Join(mnt, "system"))
}

// HasDSP is whether this device can take its microphones from a DSP of its own.
func HasDSP() bool { return true }

// UsingDSP is whether it does. The raw 96 kHz microphones are not to be had then (TapRaw).
func UsingDSP() bool { return dsp.started() }

// SetDSP follows the switch. It counts from the next restart; turning it on forgets an earlier failure and
// fetches the files now, so a unit without them says so right away.
func SetDSP(on bool) {
	c := dsp
	if on {
		_ = os.Remove(filepath.Join(c.h.dir, dspOffFile))
		_ = os.Remove(filepath.Join(c.h.dir, dspTries))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.note = ""
	if on && !c.copying && !c.started() {
		c.copying = true
		go func() {
			err := c.adopt()
			c.mu.Lock()
			defer c.mu.Unlock()
			c.copying = false
			if err != nil {
				c.note = err.Error()
				slog.Warn("dsp: not available", "err", err)
			}
			c.changedLocked()
		}()
	}
	c.changedLocked()
}

// DSPOn is what the switch shows: the setting, unless the DSP was given up.
func DSPOn() bool { return dsp.h.wanted() && dsp.off() == "" }

// OnDSPStatus is told the state in words, now and at every change.
func OnDSPStatus(f func(string)) {
	dsp.mu.Lock()
	defer dsp.mu.Unlock()
	dsp.tell = f
	dsp.changedLocked()
}

func (c *dspControl) changedLocked() {
	if c.tell != nil {
		c.tell(c.statusLocked())
	}
}

func (c *dspControl) statusLocked() string {
	want, off := c.h.wanted(), c.off()
	switch {
	case c.started() && want && off == "":
		return "Running"
	case c.started():
		return "Running, off after a restart"
	case off != "":
		return "Turned itself off: " + off
	case !want:
		return "Off"
	case c.copying:
		return "Copying files from Fire OS"
	case c.note != "":
		return "Not running: " + c.note
	}
	return "On after a restart"
}
