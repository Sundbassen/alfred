# Satellites

Satellites are the devices in each room: they hear "hey alfred", stream the
command to the hub, and play Alfred's replies. They talk to the hub over
**ESPHome's native API** (the hub connects to them, port 6053), so the same hub
code serves both kinds below. See [#54](https://github.com/Sundbassen/alfred/issues/54).

| Satellite | What it runs | Wake word |
|---|---|---|
| **Laptop / Raspberry Pi** (`make laptop`) | The Open Home Foundation's [linux-voice-assistant](https://github.com/OHF-Voice/linux-voice-assistant) (Apache-2.0), pinned to v1.1.18 (by commit) | Alfred's openWakeWord model, exported to TFLite |
| **ESP32 speaker**, e.g. the Home Assistant Voice Preview Edition | ESPHome firmware with Alfred's configuration (`esphome/voice-pe.yaml`) | a microWakeWord "hey alfred" (`trainwakeword/train-microwakeword.py`, see the main README) |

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
over mDNS as `lva-<mac>`, which the hub finds by itself. `alfred-laptop`
(`NAME=…`) is its friendly name in its device info, not in mDNS. This version talks plaintext; the ESP32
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

## Home Assistant Voice Preview Edition

`esphome/voice-pe.yaml` is Alfred's firmware for the Voice PE. It's the official configuration ([esphome/home-assistant-voice-pe](https://github.com/esphome/home-assistant-voice-pe), pinned to a commit) included as a package, with:
- your Wi-Fi;
- an API encryption key, which over-the-air updates need too;
- "hey alfred" as its only wake word: the stock ones are removed.

It works without Home Assistant, but expects the hub: with no API client for 15 minutes it reboots. It isn't fully frozen: the pinned package still pulls one component and its sounds from the upstream dev branch, and models from upstream URLs, so builds need the network.

```sh
cd satellite
make voice-pe-install                                  # ESPHome 2026.11.2 in .deps/esphome
install -m 600 esphome/secrets.yaml.example esphome/secrets.yaml   # then fill in Wi-Fi and a key (openssl rand -base64 32)
make voice-pe-config                                   # validate (copies the model from trainwakeword/models)
make voice-pe-compile                                  # build; the first build downloads ESP-IDF (~1 GB, a while)
make voice-pe-flash DEVICE=/dev/ttyACM0                # first time over USB-C; later just make voice-pe-flash (over Wi-Fi)
```

- **Flashing:** `make voice-pe-flash` keeps showing the device's log afterwards: Ctrl-C to stop.
- **The model:** train it first (`trainwakeword/train-microwakeword.py`, see the main README). To use a model from elsewhere, set `MWW_MODEL_DIR`, or put `hey_alfred.json` and `hey_alfred.tflite` into `esphome/`.
- **Sensitivity:** set `probability_cutoff` in the model's manifest (`hey_alfred.json`, tuned with `trainwakeword/evaluate-microwakeword.py`), then compile and flash again. The device's "Wake word sensitivity" setting lowers that cutoff, but nothing changes the setting without Home Assistant yet, so it stays at the manifest's cutoff.
- **The hub** finds the device over mDNS as `alfred-voice-<mac>`. Give it the key in `~/.config/alfred/satellites.json` (mode 0600), by that name or the device's MAC address:

  ```json
  {"alfred-voice-0a1b2c": "<the api_encryption_key from secrets.yaml>"}
  ```

## The hub

The hub (`backend/cmd/hub`) finds the satellites on the local network (mDNS),
answers what they hear with Alfred's skills, and serves the spoken replies for
them to play. In a second terminal:

```sh
cd backend
make hub-run   # V=1 for debug logs
```

The hub speaks with Piper when it's installed (see the main README's
[natural voice](../README.md#natural-voice-piper) section), else espeak-ng;
`-tts piper|espeak` forces one.

It logs `Found ESPHome device name=… address=…` for each device it finds, and
keeps every one that has a voice assistant. Other ESPHome devices on the network
(smart plugs and the like) are connected to once and then left alone. When a
satellite gets a new address, the hub moves over to it.

- `ALFRED_SATELLITE_KEYS`: the API encryption keys of discovered satellites
  (default `~/.config/alfred/satellites.json`, which must be mode 0600). It's a
  JSON object of keys (base64, as in the device's ESPHome configuration) by
  device name (as the hub logs it) or MAC address:

  ```json
  {"home-assistant-voice-0a1b2c": "px7tsbK3C7bp…"}
  ```

  An encrypted device without a key is left out, with a log line (the hub
  can't tell a satellite from a smart plug before connecting). At startup the
  hub logs the file and how many keys it holds.
- `ALFRED_SATELLITE_NAMES`: limit discovery to these devices, comma-separated
  names (as the hub logs them) or friendly names where the device announces one
  (ESPHome does, linux-voice-assistant doesn't).
- `ALFRED_SATELLITE_DISCOVERY=off`: no discovery; only `ALFRED_SATELLITES`.
- `ALFRED_SATELLITES`: satellites to connect to by address as well,
  comma-separated `host:port`, or `host:port#key` for a device with an API
  encryption key. A satellite both configured and discovered is connected once.
  **Known gap:** if it then moves to a new address, the hub can lose it until
  restarted; prefer discovery alone. A proper way for the hub and satellites to
  find each other is [#65](https://github.com/Sundbassen/alfred/issues/65).
- `ALFRED_HUB_MEDIA_ADDR`: where satellites fetch replies and music from (default
  `:7301`). The hub gives each satellite URLs with the address it reached the
  satellite from, so satellites must be able to reach this port.
- The other settings (database, local model, Spotify, weather) are the same as
  for `alfred`.

**Volume:** "volume up", "mute" and the rest change the satellite's own speaker
(its media player): the satellite that last heard its wake word. With several
satellites hearing at once, that's the one that woke last, until
per-satellite sessions ([#64](https://github.com/Sundbassen/alfred/issues/64)).

**Music:** an ESP32 satellite can't be a Spotify Connect receiver, so the hub
is one for each satellite: it runs a [librespot](https://github.com/librespot-org/librespot)
(MIT, unofficial, needs Spotify Premium) per satellite, named
`Alfred <the satellite's friendly name>`, and streams what it plays to the
satellite's media player. "Play some jazz" plays on the satellite that heard
it; "pause", "next" and the rest go to whatever is playing, wherever you say
them. The Spotify apps show each satellite as a speaker. A satellite without a
media player gets no receiver. Replies and timers duck the music (the
satellite does that). Setup, once:

```sh
pacman -S librespot     # or set ALFRED_LIBRESPOT to its binary
cd backend
make librespot-login    # log in in the browser; Ctrl-C once it says "Authenticated as"
```

On a headless hub, the login's browser page redirects to port 5588 on the
hub: connect with `ssh -L 5588:127.0.0.1:5588 <hub>` and open the printed URL
on your own machine, or log in on a machine with a browser and copy its
`credentials.json` to the hub.

The login is cached in `~/.config/alfred/librespot` (`ALFRED_LIBRESPOT_CACHE`)
and shared by all satellites (each receiver runs with its own copy): one
household account. A Spotify account plays on one device at a time, so
different music in two rooms at once needs two accounts. The music skill itself still needs its own login (`make
spotify-login`, see the main README). Without librespot or its login, the hub
logs that music on satellites is off and plays on `ALFRED_SPOTIFY_DEVICE`
instead.

**For now:** timers ring on every connected satellite, and follow-up
questions, "repeat that" and the list just used are shared by all satellites.
Per-satellite sessions are planned in
[#64](https://github.com/Sundbassen/alfred/issues/64).

**Wake word sensitivity:** `linux/hey_alfred.json` sets `probability_cutoff` to
0.03, the threshold Alfred's own detector uses for this model
(`backend/internal/app/app.go`). Tune it the same way (`make wakestats` in
`backend/`).

**Why TFLite:** linux-voice-assistant's wake word library (pyopen-wakeword)
only loads TFLite, and openWakeWord's own ONNX-to-TFLite converter depends on
onnx-tf, which no longer works with current onnx.
`trainwakeword/export-tflite.py` rebuilds the small classifier in TensorFlow
from the ONNX weights and checks that both give the same scores.
