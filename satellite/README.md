# Satellites

Satellites are the devices in each room: they hear "hey alfred", stream the
command to the hub, and play Alfred's replies. They talk to the hub over
**ESPHome's native API** (the hub connects to them, port 6053), so the same hub
code serves both kinds below. See [#54](https://github.com/Sundbassen/alfred/issues/54).

| Satellite | What it runs | Wake word |
|---|---|---|
| **Laptop / Raspberry Pi** (`make laptop`) | The Open Home Foundation's [linux-voice-assistant](https://github.com/OHF-Voice/linux-voice-assistant) (Apache-2.0), pinned to v1.1.18 (by commit) | Alfred's openWakeWord model, exported to TFLite |
| **ESP32 speaker**, e.g. the Home Assistant Voice Preview Edition (coming) | ESPHome firmware with Alfred's configuration | a microWakeWord "hey alfred" (coming) |

## Laptop satellite

Needs Python 3.11, 3.12 or 3.13 (linux-voice-assistant's setup looks for
`python3.11` to `python3.13` by name; 3.14 alone isn't enough), `mpv`
(libmpv), ALSA (libasound) and PipeWire/PulseAudio.
The wake word export uses the training environment (`trainwakeword/pythonvenv`)
and the trained model in `backend/models/alfred/`.

**On a Raspberry Pi:** the training environment (TensorFlow, torch) doesn't
install there. Run `make laptop-model` on the laptop, copy
`satellite/.deps/openwakeword/` to the Pi, and run
`make laptop WAKE_DIR=<that folder>` there.

```sh
cd satellite
make laptop-install   # clones linux-voice-assistant and runs its setup (a .venv in .deps/)
make laptop           # exports hey_alfred.tflite if needed, then runs the satellite
make laptop DEBUG=1   # with its debug log
```

The satellite listens on port 6053 (`PORT=…` to change it) and announces itself
over mDNS as `alfred-laptop` (`NAME=…`). This version talks plaintext; the ESP32
speakers will use ESPHome's encryption. It listens only on the address of the
default network interface (its log: `Server started (host=…)`), not on
127.0.0.1, so the hub connects to that address.

**The wake sound:** when it hears "hey alfred", the satellite plays a short
chime and streams the command at the same time, so you can say "hey alfred,
what time is it" in one go.

- `WAKE_SOUND=<file>` plays another sound (an absolute path, or one relative
  to `satellite/`), and `WAKE_SOUND=none` plays nothing.
- `LISTEN_DURING_CHIME=0` waits until the sound has played out before
  streaming (linux-voice-assistant's default): at least about 0.9 s, even with
  a short sound or `none`. Anything said meanwhile is lost, so you have to
  pause after the wake word.

Not verified yet: the mic hears the chime too, and whether that ever upsets
the hub's speech recognition.

## The hub

The hub (`backend/cmd/hub`) connects to the satellites, answers what they hear
with Alfred's skills, and serves the spoken replies for them to play. In a
second terminal:

```sh
cd backend
ALFRED_SATELLITES=<satellite-ip>:6053 make hub-run   # V=1 for debug logs
```

- `ALFRED_SATELLITES`: comma-separated `host:port`, or `host:port#key` for a
  device with an API encryption key (ESPHome speakers).
- `ALFRED_HUB_MEDIA_ADDR`: where satellites fetch replies from (default
  `:7301`). The hub gives each satellite URLs with the address it reached the
  satellite from, so satellites must be able to reach this port.
- The other settings (database, local model, Spotify, weather) are the same as
  for `alfred`.

**For now:** timers ring on every connected satellite, and follow-up
questions, "repeat that" and the list just used are shared by all satellites.
Per-satellite sessions come with the full hub.

**Wake word sensitivity:** `linux/hey_alfred.json` sets `probability_cutoff` to
0.03, the threshold Alfred's own detector uses for this model
(`backend/internal/app/app.go`). Tune it the same way (`make wakestats` in
`backend/`).

**Why TFLite:** linux-voice-assistant's wake word library (pyopen-wakeword)
only loads TFLite, and openWakeWord's own ONNX-to-TFLite converter depends on
onnx-tf, which no longer works with current onnx.
`trainwakeword/export-tflite.py` rebuilds the small classifier in TensorFlow
from the ONNX weights and checks that both give the same scores.
