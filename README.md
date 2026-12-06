# Alfred

A local-first voice assistant written in Go. Say "hey alfred, what time is it" and Alfred answers out loud. Wake word detection, speech-to-text and command matching all run on your own machine.

> **Status: early.** A few commands so far (the time, timers/alarms/reminders, Spotify), Linux only, and you train your own wake word model (see [Wake word model](#wake-word-model)). The roadmap lives in the [issues](https://github.com/Sundbassen/alfred/issues), starting with [#2](https://github.com/Sundbassen/alfred/issues/2).

## How it works

```
microphone (16 kHz mono)
   │
   ▼
wake word ─── openWakeWord model via ONNX Runtime, streamed in 80 ms steps;
   │          fires mid-sentence, so "hey alfred what time is it" works in one breath
   ▼
endpointing ─ records the command until a 600 ms silence gap (adaptive RMS or Silero VAD)
   │
   ▼
speech-to-text ─ whisper.cpp (base.en), biased toward the known command phrases
   │
   ▼
command matching ─ normalization + token overlap against each command's phrases
   │
   ▼
reply ─────── Piper, a natural local voice (optional; espeak-ng otherwise)
```

When Alfred asks something back ("You have 2 timers. Which one?", "Should I create it?"), it listens for the answer for a few seconds without the wake word. Questions no command covers (three words or more: sums, unit conversions, general knowledge) go to the local model, which answers only when it's confident ("I'm not sure about that." otherwise); a cloud model for what it can't answer is planned ([#2](https://github.com/Sundbassen/alfred/issues/2)). Anything else gets "Sorry, I didn't catch that."

## Requirements

- Linux (the mic goes through [miniaudio](https://miniaud.io/) via malgo; developed on Manjaro with PipeWire)
- Go ≥ 1.27, a C/C++ toolchain, cmake, git, curl (coming from Go 1.25, run `make install` again: it leaves llama.cpp's packaging specs out, which Go 1.27 refuses to build next to)
- `espeak-ng` for spoken replies (or run with `-tts none`), unless you set up the natural voice ([Piper](#natural-voice-piper))
- `paplay` (PulseAudio or PipeWire's pulse utilities; `libpulse` on Arch) for the timer chime and the Piper voice in `./alfred`; without it timers only speak, and `./alfred` speaks with espeak-ng (the hub doesn't need it)
- `wpctl` (WirePlumber) for the volume commands (or point `ALFRED_WPCTL` at it); without it they're left out
- `pw-play` (PipeWire) for the review tool
- Python 3.11 and, ideally, an NVIDIA GPU for training the wake word model

## Setup

```sh
cd backend
make install        # builds whisper.cpp (pinned) and fetches ONNX Runtime into .deps/ (once)
./download-model.sh # Whisper base.en, openWakeWord feature models, Silero VAD -> models/
```

Both `.deps/` and `models/` are gitignored. After `make build`, `./alfred` can also be run directly, without `make`.

### Wake word model

Alfred needs a wake word classifier at `backend/models/alfred/hey_alfred.onnx`. No model is published (see [Licenses](#third-party-components-and-licenses)), so you train your own with [`trainwakeword/`](trainwakeword/), a wrapper around the [openWakeWord](https://github.com/dscripka/openWakeWord) training pipeline:

```sh
cd trainwakeword
python3.11 -m venv pythonvenv && . pythonvenv/bin/activate
pip install -r requirements.txt
git clone https://github.com/rhasspy/piper-sample-generator.git
./train-wakeword.py --phrase "hey alfred" --output ./models
cp models/hey_alfred.onnx ../backend/models/alfred/
```

Training generates synthetic samples with Piper, downloads ~3 GB of negative features and augmentation data, and takes hours. Once Alfred is running, you can retrain with your own voice (see [Improving the wake word](#improving-the-wake-word)).

## Usage

```sh
cd backend
make run                  # listen for "hey alfred"
make run SAVE=1           # also save wake word clips and commands to .recordings/
make run V=1              # verbose: audio level / wake word score stats every ~5 s, whisper.cpp output
make replay WAV=file.wav  # run a recorded wav (16 kHz mono s16) through the pipeline
make test                 # tests with the right cgo flags (models optional; tests skip without them)
```

Flags for `./alfred`: `-vad rms|silero` (silence detector), `-tts auto|piper|espeak|none` (`auto`: Piper if installed, else espeak-ng), `-save`, `-near-miss 0.005` (with `-save`: the score from which an undetected utterance counts as a near miss), `-v` (verbose; the stats are what you tune the silence and wake word thresholds with).

### Improving the wake word

With `make run SAVE=1`, every detection and every near miss is saved to `backend/.recordings/wakeword/`, with its score in the file name.

```sh
make review                # label each clip: y = the wake word, x = not the wake word, n = delete
make wakestats ATTEMPTS=40 # detection rate and false triggers per hour, at each threshold
```

Reviewed clips feed back into training:

```sh
./train-wakeword.py --phrase "hey alfred" --output ./models \
    --custom-samples ../backend/.recordings/validated \
    --custom-negatives ../backend/.recordings/negative
```

The measurement protocol is in [#3](https://github.com/Sundbassen/alfred/issues/3).

### Wake word for ESP32 satellites (microWakeWord)

ESP32 satellites such as the Home Assistant Voice Preview Edition detect the wake word on the device with [microWakeWord](https://github.com/kahrendt/microWakeWord) (Apache-2.0), a different kind of model from the openWakeWord one above. `trainwakeword/train-microwakeword.py` trains "hey alfred" for it: a scripted version of microWakeWord's training notebook. It needs the openWakeWord setup above (its `pythonvenv` and `piper-sample-generator` generate the samples), plus a virtualenv of its own:

```sh
cd trainwakeword
python3.11 -m venv microvenv && . microvenv/bin/activate
pip install -r requirements-microwakeword.txt
./train-microwakeword.py --smoke                     # minutes: checks every stage runs, into models-smoke/ (the model is no good)
./train-microwakeword.py                             # the real model, into models/: several GB of downloads and hours on a GPU
./evaluate-microwakeword.py models/hey_alfred.json   # detection rate and false triggers on your recordings
```

- **What it does:** trains on the synthetic samples plus your reviewed clips (`backend/.recordings/validated`, and `negative` as negatives), each a set of its own once there are at least 6, so a few dozen of your clips count next to thousands of synthetic ones. It writes `hey_alfred.tflite` with the `hey_alfred.json` manifest ESPHome loads.
- **Resuming:** an interrupted run resumes at the stage where it stopped, except the training itself, which starts over. A stage is built again when its inputs changed (the phrase, the number of samples, your clips, the augmentation settings). It doesn't train again when a model exists for the same features and settings; `--retrain` trains from scratch.
- **The cutoff:** set `probability_cutoff` in the manifest from `evaluate-microwakeword.py`'s table.
- **Honest numbers:** clips used in training flatter the model. Train with `--custom-samples` and `--custom-negatives` pointing at part of your clips, and evaluate with `--positives` and `--negatives` on the rest.
- **The GPU:** TensorFlow trains on it when CUDA and cuDNN are installed on the system in versions it supports (see [TensorFlow's install page](https://www.tensorflow.org/install/pip) for TensorFlow 2.22; on Arch, `pacman -S cuda cudnn`). The script logs the GPUs it found before training and warns when there are none (then it trains on the CPU, much slower).
- **Licenses:** the augmentation data (AudioSet, FMA, MIT impulse responses) and microWakeWord's negative spectrograms (CC BY-NC 4.0) have mixed licenses, so a model trained with them is for non-commercial personal use.
- **Flashing it** onto the Voice PE: see [satellite/README.md](satellite/README.md#home-assistant-voice-preview-edition).

## Natural voice: Piper

Without Piper, Alfred speaks with espeak-ng, which sounds robotic. [Piper](https://github.com/OHF-Voice/piper1-gpl) is a natural neural voice that runs on your machine:

```sh
cd backend
make install-piper         # a virtualenv with piper-tts in .deps/piper (needs Python 3.9-3.13)
./download-model.sh --tts  # the "joe" voice (en_US, ~63 MB)
make run                   # or make hub-run: both use Piper when it's installed
```

Alfred runs Piper's HTTP server as a child process and asks it for each reply (loading the voice takes ~0.5 s at startup; a reply a fraction of a second). Without it, Alfred speaks with espeak-ng and logs why. `ALFRED_PIPER_VOICE` picks another [Piper voice](https://huggingface.co/rhasspy/piper-voices) (its `.onnx` with the `.onnx.json` next to it; check its license in its model card), `ALFRED_PIPER_PYTHON` another Piper install, and `-tts` forces a voice.

## Local intent model (optional)

The phrase templates only understand phrasings they list. A small local model catches the rest ("could you throw on some queen", "turn the music off"). It's tried only when the templates miss, and runs on your machine via llama.cpp:

```sh
cd backend
make install                 # also builds llama.cpp's llama-server into .deps/
./download-model.sh --llm    # Ministral 3 3B Instruct, Q4_K_M (~2.1 GB, Apache-2.0)
make run
```

Alfred starts `llama-server` as a child process, loads and warms the model in the background, and stops it on exit. Until the model is warm, misses get "Sorry, I didn't catch that." (questions too). Without the model file the model tier and local answers are left out.

Settings: `ALFRED_INTENT_MODEL_FILE`, `ALFRED_INTENT_MODEL_THREADS` (default 4), and `ALFRED_INTENT_MODEL_TIMEOUT` (default 3s; slower answers fall through).

On a laptop CPU, Ministral 3 3B answers in ~2–3 s, so it's a fallback, not a fast path. Model choice is tracked in [#26](https://github.com/Sundbassen/alfred/issues/26).

### Questions, sums and conversions

The same model answers what no command covers: "what's 15 times 23", "how many grams in a pound", "what's 30 degrees Celsius in Fahrenheit", "who wrote Hamlet". The model only works out what's asked; Alfred computes sums and conversions itself, so the numbers are exact. Free-text answers are only said when the model was confident of them, measured from its token probabilities; otherwise "I'm not sure about that." Obscure questions it would make answers up for get that. A question takes several seconds on a CPU. A cloud model for what the local one can't answer is planned ([#2](https://github.com/Sundbassen/alfred/issues/2)).

`ALFRED_TEST_MODEL=1 make test` runs the answers against the real model, logging each answer's confidence.

## Everyday commands

- "what time is it", "what's the date", "what day is it"
- "never mind" (Alfred stays quiet), "repeat that", "what can you do"
- "volume up", "quieter", "set the volume to 4", "mute", "unmute": the speaker's output (PipeWire's default sink, through `wpctl`), which covers Alfred's voice and the music together. With the hub, it's the satellite's speaker (see [satellite/README.md](satellite/README.md))

## Timers, alarms and reminders

One command, phrased three ways. What you say decides which it is:

| Say | It is | When it goes off |
|---|---|---|
| "set a timer for 10 minutes", "set a 5 minute timer" | timer | chime + "Your timer for 10 minutes is done." |
| "wake me up at 7 a.m.", "set an alarm for half past 6" | alarm | chime only |
| "remind me to call my mom in 10 minutes", "remind me at 7 to take my pills" | reminder | chime + "Reminder: call your mom." |

It repeats every 10 seconds, for up to 5 minutes, until you say "hey alfred, stop". "How much time is left?" and "what alarms do I have?" list them; "cancel the timer", "cancel my 7 o'clock alarm", "cancel the reminder to call mom" and "cancel all timers" cancel them. "Snooze" (9 minutes, or "snooze for 5 minutes") puts a ringing one off; "add 5 minutes to the timer" extends one. A clock time without am/pm means the next one: at 22:00, "at 7" is 07:00 tomorrow; at 10:00, it's 19:00. Timers are saved in Alfred's local database (`~/.local/state/alfred/alfred.db`, or `ALFRED_DB`), so they survive a restart. One that came due while Alfred was off goes off late if it's less than an hour overdue; older ones are dropped.

## Weather

"What's the weather", "what's the weather tomorrow", "what's the forecast for Friday", "will it rain on Thursday", "do I need an umbrella": the current weather and the coming week, from [Open-Meteo](https://open-meteo.com) (no API key). Set the speaker's location to enable it:

```sh
export ALFRED_WEATHER_LATITUDE=55.6761 ALFRED_WEATHER_LONGITUDE=12.5683
export ALFRED_WEATHER_PLACE=Copenhagen   # optional, said in the answers
```

Answers are metric. The location is sent to Open-Meteo with each forecast request (at most every 10 minutes).

## Lists

Lists you create and fill by voice, kept in the local database (`~/.local/state/alfred/alfred.db`) for now; a cloud backend that shares them with your phone is planned ([#39](https://github.com/Sundbassen/alfred/issues/39)).

- "create a list called shopping", "start a packing list"
- "add milk, eggs and bread to the shopping list", "put socks on my packing list"; "add milk to the list" goes to the list you used in the last 5 minutes, or your only list, or Alfred asks which one
- "remove eggs from the shopping list", "what's on my shopping list", "clear the shopping list", "delete the packing list" (Alfred asks before throwing items away), "what lists do I have"
- Adding to a list that doesn't exist: "You don't have a list called camping. Should I create it?"

## Music (Spotify)

The music skill plays Spotify on Alfred's own speaker: "play daft punk", "play a radio with daft punk and justice" (a shuffled mix of only those artists), "pause", "play" (resume), "next song", "go back", "what's playing", "shuffle" / "shuffle off", and a sleep timer: "stop the music in 30 minutes" ("pause", "stop" or "cancel the sleep timer" cancels it).

Alfred logs in **once** with your own Spotify app (OAuth Authorization Code with PKCE, as in Home Assistant and OpenVoiceOS) and controls playback through the Spotify Web API. It plays on a Spotify Connect receiver running on the same box.

1. **Create a Spotify app** at [developer.spotify.com](https://developer.spotify.com/dashboard): select *Web API*, and add the redirect URI `http://127.0.0.1:8888/callback`. The app owner needs **Spotify Premium** (Development Mode rule since February 2026).
2. **Configure Alfred:**
   ```sh
   export ALFRED_SPOTIFY_CLIENT_ID=<your app's client ID>
   # optional: ALFRED_SPOTIFY_DEVICE (default "Alfred"), ALFRED_SPOTIFY_TOKEN_FILE (default ~/.config/alfred/spotify-token.json)
   ```
3. **Log in once:** `make spotify-login`, open the printed URL and approve. On a headless box, run it on a machine with a browser and copy the token file over.
4. **Make the box a speaker:** run a Spotify Connect receiver named like `ALFRED_SPOTIFY_DEVICE`, e.g. [spotifyd](https://github.com/Spotifyd/spotifyd) (`pacman -S spotifyd`, `device_name = "Alfred"` in `~/.config/spotifyd/spotifyd.conf`). Any Connect receiver works (go-librespot, Spotify Soloist), since Alfred addresses it by name. With the hub, each satellite gets its own receiver instead (see [satellite/README.md](satellite/README.md)).
5. `make run`, then say "hey alfred, play daft punk".

Without `ALFRED_SPOTIFY_CLIENT_ID`, or without a login, Alfred runs without the music skill and logs why. Spotify removed its recommendations API for new apps, so a "radio" is a mix of the named artists, not a discovery station.

## Satellites

Alfred is splitting into satellites in each room and a hub ([#54](https://github.com/Sundbassen/alfred/issues/54)). A laptop can already act as a satellite, and there's firmware for the Home Assistant Voice Preview Edition: see [satellite/README.md](satellite/README.md).

## Project layout

`backend/` has three layers: `cmd/` may import anything, `skills/` may import `internal/`, and `internal/` may import only `internal/` (`make layers` checks this). The full description is in [`.claude/rules/project-patterns.md`](.claude/rules/project-patterns.md).

| Path (under `backend/`) | What's there |
|---|---|
| `cmd/alfred`, `cmd/replaywav`, … | the binaries; development tools are `replaywav`, `reviewrecordings`, `wakestats`, `micdebug` |
| `cmd/internal/wiring` | the composition root: builds the providers and registers every skill (`skills.go`) |
| `skills/<skill>` | what Alfred can do, one package per skill: intent types, handlers, `Register(router, deps...)`. `clock` is the first; providers for a skill go in `skills/<skill>/<skill>service` |
| `internal/assistant` | intents and the router: each intent is a Go type, `assistant.Handle[I]` registers its handler |
| `internal/assistant/match` | the local recognizer: matches transcripts against each intent's example phrases |
| `internal/app` | wires the voice framework and answers transcripts (`Assistant`) |
| `internal/voice` | the voice framework: `listener` (wake word → command), `wakeword`, `stt` (whisper.cpp), `vad`, `mic`, `tts`, `recorder` |
| `internal/platform` | shared helpers: `fault` (error categories), PCM/wav, ONNX Runtime, logging |

Wake word training is in `trainwakeword/`.

## Privacy

Everything runs locally; no audio or text leaves your machine. With `SAVE=1`, voice recordings are written to `backend/.recordings/` (gitignored). Timers, alarms and reminders (including reminder messages) are kept in a local SQLite file, `~/.local/state/alfred/alfred.db` (mode 0600). The weather skill, when configured, sends the speaker's coordinates to Open-Meteo. The planned LLM fallback ([#2](https://github.com/Sundbassen/alfred/issues/2)) will send the *transcript* of unrecognized requests to the Claude API, and only when enabled.

## Third-party components and licenses

Alfred downloads or builds these; none are included in the repository.

| Component | Used for | License |
|---|---|---|
| [whisper.cpp](https://github.com/ggerganov/whisper.cpp) and its Whisper models | speech-to-text | MIT |
| [llama.cpp](https://github.com/ggml-org/llama.cpp) (`llama-server`) | runs the local intent model | MIT |
| [Ministral 3 3B Instruct](https://huggingface.co/mistralai/Ministral-3-3B-Instruct-2512-GGUF) (Mistral AI) | local intent model (optional) | Apache-2.0 |
| [ONNX Runtime](https://github.com/microsoft/onnxruntime) | running the wake word and VAD models | MIT |
| [microWakeWord](https://github.com/kahrendt/microWakeWord) and its negative spectrograms ([kahrendt/microwakeword](https://huggingface.co/datasets/kahrendt/microwakeword)) | training the on-device wake word for ESP32 satellites (training only) | code: Apache-2.0; negative spectrograms: CC BY-NC 4.0 (non-commercial) |
| [openWakeWord](https://github.com/dscripka/openWakeWord) | wake word feature models and training pipeline | code: Apache-2.0. Pre-trained models: **CC BY-NC-SA 4.0 (non-commercial)**. Its README doesn't say whether this covers the `melspectrogram.onnx` / `embedding_model.onnx` feature models Alfred downloads, so treat them as non-commercial. |
| [SQLite](https://sqlite.org) via [modernc.org/sqlite](https://gitlab.com/cznic/sqlite) | the local database (timers) | SQLite: public domain; modernc.org/sqlite: BSD-3-Clause |
| [sqlc](https://github.com/sqlc-dev/sqlc) | generates the database query code (development only) | MIT |
| ESPHome API definition (`api.proto`) from [aioesphomeapi](https://github.com/esphome/aioesphomeapi) | the protocol between hub and satellites (vendored in `backend/proto/esphome`) | MIT |
| [flynn/noise](https://github.com/flynn/noise) | Noise encryption for ESPHome connections | BSD-3-Clause |
| [libp2p/zeroconf](https://github.com/libp2p/zeroconf), [miekg/dns](https://github.com/miekg/dns) | finding satellites on the local network (mDNS) | MIT, BSD-3-Clause |
| [buf](https://github.com/bufbuild/buf), [protoc-gen-go](https://github.com/protocolbuffers/protobuf-go) | generate Go from the `.proto` files (development only) | Apache-2.0, BSD-3-Clause |
| [Open-Meteo](https://open-meteo.com) | weather forecasts (API, nothing downloaded) | data: CC BY 4.0 ("Weather data by Open-Meteo.com") |
| [Silero VAD](https://github.com/snakers4/silero-vad) | optional silence detector | MIT |
| [miniaudio](https://miniaud.io/) via [malgo](https://github.com/gen2brain/malgo) | microphone | miniaudio: public domain / MIT-0; malgo: Unlicense |
| [ESPHome](https://github.com/esphome/esphome) and the Voice PE configuration ([esphome/home-assistant-voice-pe](https://github.com/esphome/home-assistant-voice-pe)) | the Voice PE satellite firmware (built from `satellite/esphome/voice-pe.yaml`, not included) | ESPHome License: MIT (Python, YAML), GPL-3.0 (the C++ runtime, so the built firmware) |
| [librespot](https://github.com/librespot-org/librespot) | the hub's Spotify Connect receivers for satellites (optional, installed separately, unofficial, needs Premium) | MIT |
| [Piper](https://github.com/OHF-Voice/piper1-gpl) | the natural voice (optional), and synthetic samples for wake word training | GPL-3.0 (piper-tts): installed separately and run as its own program, not part of Alfred |
| Piper voice "joe" ([rhasspy/piper-voices](https://huggingface.co/rhasspy/piper-voices)) | the natural voice's default voice | trained on a CC0 dataset ([OHF-Voice/voice-datasets](https://github.com/OHF-Voice/voice-datasets)) |

A wake word model you train yourself is shaped by its training data (openWakeWord's negative features, microWakeWord's negative spectrograms, the augmentation data, Piper voices), so check those licenses before redistributing one.

## License

Alfred's own code is [MIT](LICENSE).
