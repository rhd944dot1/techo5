//go:build dot && cannoli && !brownie && !churro

package all

// boardTemp is what only the Echo Dot 5th gen has: its Board temperature (near room) diagnostic sensor (#885)
// and the switch for its DSP with what became of it.
func boardTemp() []string { return []string{"board_temperature", "microphone_dsp", "microphone_dsp_status"} }
