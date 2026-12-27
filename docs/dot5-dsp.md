# The Echo Dot 5th gen's DSP as the microphone (experimental)

Fire OS on the Echo Dot 5th gen (`cannoli`) does not listen to the microphones itself. A HiFi5 DSP takes
them, takes out what the speaker plays, combines them, and hands on one finished channel. TECHO5 normally
leaves the DSP alone and does that work in the daemon. With **Microphone DSP** on, the wake word and the
requests sent to Home Assistant use the DSP's channel instead.

It is **off by default** and an experiment: it loads two kernel modules and a firmware of Amazon's.

## What it needs

- An Echo Dot 5th gen on its own 5.4 kernel. The modules fit no other.
- Fire OS still in slot A. The files (`acs_audio_client.ko`, `voice_dsp_card.ko`, `dsp_cancheese.bin`) are
  copied from there to `/store/techo5/dsp` on the device. TECHO5 does not contain or download them. A Dot
  converted to TECHO5 only has nothing to copy from.

## Turning it on

1. In Home Assistant, on the device's microphone page, turn on **Microphone DSP**.
2. **Microphone DSP status** reads **On after a restart** once the files are copied. If it says **Not
   running**, the reason is behind it.
3. Restart the device with its **Restart** button. The status then reads **Running**.

To go back, turn the switch off and restart. `/store/techo5/dsp` can then be deleted.

To compare the two without a restart, with SSH on: `touch /run/techo5/dsp-bypass` makes the daemon's own
processing the one that is heard, and deleting the file goes back to the DSP. It takes up to 10 seconds.
The daemon's own side then works from the microphones as the DSP's stream carries them, so it is close to
the normal capture but not the same.

## When something goes wrong

- Before the DSP is started, any failure leaves the Dot on its normal capture.
- After that the normal capture cannot be opened until the next restart. If the DSP does not come up, or
  gives no sound for two minutes, or the daemon keeps stopping, the switch turns itself off and the Dot
  restarts once. The status says why.
- If the Dot restarts or hangs twice in a row before the DSP has worked for two minutes, it is left off.
- A kernel that hangs does not restart by itself: pull the plug. The rule above then applies.
- While an update is on trial the DSP is not started, and is back at the restart after that.

## What does not work with it

- **Presence detection**: it needs the microphones at 96 kHz, and the DSP hands on 16 kHz.
- **External ASP**, for the same reason: TECHO5 stays on Built-in.
- **Microphone mixing**, **echo cancellation** and **echo canceller** no longer change what is heard. Gain,
  noise reduction and leveling still do.

The DSP is not told the volume, or whether the Dot is listening or speaking, as Fire OS tells it.

## What was measured

One home, few samples: a hint, not a benchmark. For most of it the Dots ran an earlier build of the same
capture, started by a script.

- A song from the Dot at 20% volume, the same recording through both, word errors out of 30 (Whisper):

  | | about 6 m | 2 to 3 m |
  |---|---|---|
  | DSP | 5 | 4 |
  | Daemon, Superdirective beam | 27 | 8 to 9 |
  | Daemon, Center mic | 12 | 8 |

  The daemon's side was replayed on a PC, with one microphone mix for everything. Since dot-v1.0.117 a request
  comes from the center microphone while the beam hears the wake word, so for requests Center mic is the row
  to compare with. Another owner's test of 114 wake words over music found the beam ahead of Center mic, so
  rooms and units differ.
- Two days of daily use on two Dots, against the days before without the DSP. Real commands: short, some
  mumbled, with whatever was going on in the room.

  | | Living room (TLV320ADC5140), without | with the DSP | Kitchen (AK5704), without | with the DSP |
  |---|---|---|---|---|
  | Recordings | 149 | 50 | 55 | 22 |
  | Level, 10th to 90th percentile | 24 dB | 5 dB | 8 dB | 4 dB |
  | Speech over noise, median | 26 dB | 26 dB | 25 dB | 20 dB |
  | Word errors, Whisper medium | 26% | 33% | 24% | 33% |
  | Word errors, Whisper large-v3 | 29% | 25% | 20% | 31% |

  So the level is much steadier, but better recognition in daily use has **not** been shown: three
  of the four word error rates are worse. The commands were not the same ones before and after, and there
  are few of them.
- Both converters work: the TLV320ADC5140 and the AK5704.

## How it works

`voice_dsp_card.ko` makes the DSP a sound card. Setting `ADSP Enable` to `ADF` loads the firmware, and
`ADF_State` reads 1 when it runs. Its streams are set up with commands written to the
`DSP_Message_Channel` control. TECHO5 reads `DSP_DEBUG_STREAM`: nine channels at 16 kHz in one clock, with
the three raw microphones (0 to 2), the playback (3 and 4) and the finished output (7). The raw channels
keep feeding the sensors and the light.

The DSP and the daemon both read the microphones through the memory interface UL9, which has one buffer
address and one rate, so only one of them can. On one unit, opening UL9 after the DSP had run hung the
device. That is why every change takes a restart.

The code is in `echod/internal/hardware/mic/dsp_cannoli.go` (the capture) and `dsp_start_cannoli.go` (the
files, the start and the way back). The log lines start with `dsp:`.
