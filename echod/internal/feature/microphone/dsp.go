package microphone

import (
	"log/slog"
	"sync"

	esphome "github.com/ygelfand/go-esphome-device"

	"github.com/HuskerMinion/techo5/echod/internal/component"
	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/mic"
)

// dspKnobs is the switch for the device's own DSP and what became of it, only on a device that has one
// the daemon can use (the Echo Dot 5th gen, mic.HasDSP).
type dspKnobs struct {
	sw    *esphome.Switch
	state *esphome.TextSensor
}

var dspOnce = sync.OnceValue(func() *dspKnobs {
	k := &dspKnobs{
		sw: &esphome.Switch{Base: esphome.Base{
			ObjectID: "microphone_dsp", Name: "Microphone DSP", Icon: "mdi:chip",
			Category: esphome.CategoryConfig, DeviceID: component.DeviceMicrophone,
		}},
		state: &esphome.TextSensor{Base: esphome.Base{
			ObjectID: "microphone_dsp_status", Name: "Microphone DSP status", Icon: "mdi:chip",
			Category: esphome.CategoryDiagnostic, DeviceID: component.DeviceMicrophone,
		}},
	}
	k.sw.OnCommand = func(on bool) {
		if err := config.Set().Microphone().DSP(on); err != nil {
			slog.Error("saving the microphone DSP setting failed", "err", err)
			k.sw.Set(mic.DSPOn())
			return
		}
		mic.SetDSP(on)
		k.sw.Set(mic.DSPOn())
		slog.Info("setting changed", "setting", "microphone DSP", "using", on)
	}
	return k
})

func dspEntities() []esphome.Entity {
	if !mic.HasDSP() {
		return nil
	}
	k := dspOnce()
	return []esphome.Entity{k.sw, k.state}
}

func restoreDSP() {
	if !mic.HasDSP() {
		return
	}
	k := dspOnce()
	k.sw.Set(mic.DSPOn())
	mic.OnDSPStatus(k.state.Set)
}
