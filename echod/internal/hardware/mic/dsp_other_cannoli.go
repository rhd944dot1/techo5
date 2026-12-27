//go:build dot && cannoli && brownie && !churro && !laser

package mic

// boardGainHeld is false: the DSP capture is the Echo Dot 5th gen's (dsp_cannoli.go).
func boardGainHeld() bool { return false }
