//go:build !dot || !cannoli || brownie || churro

package mic

// Only the Echo Dot 5th gen takes its microphones from its DSP (dsp_cannoli.go).

func prepareDSP()              {}
func HasDSP() bool             { return false }
func UsingDSP() bool           { return false }
func SetDSP(bool)              {}
func DSPOn() bool              { return false }
func OnDSPStatus(func(string)) {}
