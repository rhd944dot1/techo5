package alsa

import (
	"encoding/binary"
	"fmt"
	"unsafe"
)

// WriteTLV writes a bytes control through SNDRV_CTL_IOCTL_TLV_WRITE, the only way in to a control that
// takes no ELEM_WRITE (the Echo Dot 5th gen's "DSP_Message_Channel").
func (m *Mixer) WriteTLV(c Control, data []byte) error {
	if len(data)%4 != 0 {
		return fmt.Errorf("alsa: TLV length %d is not a multiple of 4", len(data))
	}
	buf := make([]byte, 8+len(data))
	binary.LittleEndian.PutUint32(buf[0:], c.Numid)
	binary.LittleEndian.PutUint32(buf[4:], uint32(len(data)))
	copy(buf[8:], data)
	if err := ioctl(m.f.Fd(), ioc(3, 'U', 0x1b, 8), unsafe.Pointer(&buf[0])); err != nil {
		return fmt.Errorf("alsa: TLV %q: %w", c.Name, err)
	}
	return nil
}
