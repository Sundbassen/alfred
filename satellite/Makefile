# Alfred's satellites: the devices in each room that hear "hey alfred" and
# play Alfred's replies, talking to the hub over ESPHome's native API (#54).
#
# The laptop satellite is the Open Home Foundation's linux-voice-assistant
# (Apache-2.0), pinned below, with Alfred's own openWakeWord model. It's not
# our code: we install, configure and run it.
#
#   make laptop-install   # clone linux-voice-assistant and set up its virtualenv
#   make laptop           # run it (exports the wake word model first if needed)

.PHONY: laptop-install laptop-model laptop

DEPS_DIR ?= $(CURDIR)/.deps

LVA_REPO := https://github.com/OHF-Voice/linux-voice-assistant.git
# v1.1.18, pinned by commit (tags can move). Its own Python dependencies
# are version ranges, so the install isn't fully frozen.
LVA_REF := b55d36af522c263eeed4e023d6ebf30da47e4710
LVA_DIR := $(DEPS_DIR)/linux-voice-assistant

# Alfred's wake word, exported from ONNX to TFLite (pyopen-wakeword only
# loads TFLite) with the training environment's Python.
WAKE_MODEL_ONNX ?= $(CURDIR)/../backend/models/alfred/hey_alfred.onnx
TRAIN_PYTHON ?= $(CURDIR)/../trainwakeword/pythonvenv/bin/python
# Where the exported model and its config go (--wake-word-dir). Override it
# to run with a model exported on another machine, e.g. on a Raspberry Pi.
WAKE_DIR ?= $(DEPS_DIR)/openwakeword

NAME ?= alfred-laptop
PORT ?= 6053

# The sound when the satellite hears the wake word: a file (absolute, or
# relative to satellite/), or none for silence. The default is
# linux-voice-assistant's short (0.4 s) chime rather than its 0.9 s one.
WAKE_SOUND ?= $(LVA_DIR)/sounds/wake_word_triggered_old.wav
SILENCE := $(DEPS_DIR)/silence.wav
WAKE_SOUND_FILE = $(if $(filter none,$(WAKE_SOUND)),$(SILENCE),$(WAKE_SOUND))
# Stream the command while the wake sound plays, so words said straight
# after "hey alfred" reach the hub. 0: wait until the sound has played out
# (linux-voice-assistant's default), at least about 0.9 s even with a short
# sound or none, losing what is said meanwhile.
LISTEN_DURING_CHIME ?= 1

laptop-install:
	@if [ ! -d "$(LVA_DIR)/.git" ]; then \
		git init -q $(LVA_DIR) && git -C $(LVA_DIR) remote add origin $(LVA_REPO); \
	fi
	@if [ "$$(git -C $(LVA_DIR) rev-parse HEAD 2>/dev/null)" != "$(LVA_REF)" ]; then \
		git -C $(LVA_DIR) fetch -q --depth 1 origin $(LVA_REF) && git -C $(LVA_DIR) checkout -q FETCH_HEAD; \
	fi
	cd $(LVA_DIR) && ./script/setup
	@echo "linux-voice-assistant $(LVA_REF) installed in $(LVA_DIR)"

laptop-model: $(WAKE_DIR)/hey_alfred.tflite $(WAKE_DIR)/hey_alfred.json

# The weights live in the .onnx.data file next to the .onnx. The script
# writes the .tflite only once it matches the ONNX model's scores; a change
# to it exports again.
EXPORT_SCRIPT := ../trainwakeword/export-tflite.py
$(WAKE_DIR)/hey_alfred.tflite: $(WAKE_MODEL_ONNX) $(wildcard $(WAKE_MODEL_ONNX).data) $(EXPORT_SCRIPT)
	mkdir -p $(WAKE_DIR)
	$(TRAIN_PYTHON) -I $(EXPORT_SCRIPT) $(WAKE_MODEL_ONNX) $@

$(WAKE_DIR)/hey_alfred.json: linux/hey_alfred.json
	mkdir -p $(WAKE_DIR)
	cp linux/hey_alfred.json $@

# A 10 ms silent wav for WAKE_SOUND=none (linux-voice-assistant always plays
# a wake sound).
$(SILENCE):
	mkdir -p $(DEPS_DIR)
	python3 -I -c 'import sys, wave; w = wave.open(sys.argv[1], "wb"); w.setnchannels(1); w.setsampwidth(2); w.setframerate(16000); w.writeframes(bytes(320)); w.close()' $@

# Run the satellite: it listens on PORT for the hub (ESPHome native API,
# plaintext in this version) and announces itself over mDNS. DEBUG=1 for its
# debug log. Without the ONNX model on this machine (a Pi, with WAKE_DIR set
# to a model exported on the laptop), it runs with what is in WAKE_DIR.
laptop: $(if $(wildcard $(WAKE_MODEL_ONNX)),laptop-model) $(filter $(SILENCE),$(WAKE_SOUND_FILE))
	@if [ ! -x "$(LVA_DIR)/.venv/bin/linux-voice-assistant" ]; then \
		echo "Run make laptop-install first."; exit 1; \
	fi
	@if [ ! -f "$(WAKE_DIR)/hey_alfred.tflite" ] || [ ! -f "$(WAKE_DIR)/hey_alfred.json" ]; then \
		echo "No wake word model in $(WAKE_DIR): train one (trainwakeword/), or set WAKE_DIR."; exit 1; \
	fi
	@if [ ! -f "$(WAKE_SOUND_FILE)" ]; then \
		echo "No wake sound $(WAKE_SOUND_FILE): set WAKE_SOUND to a file, or to none."; exit 1; \
	fi
	$(LVA_DIR)/.venv/bin/linux-voice-assistant \
		--name $(NAME) \
		--port $(PORT) \
		--wake-word-dir $(WAKE_DIR) \
		--wake-model hey_alfred \
		--preferences-file $(DEPS_DIR)/preferences.json \
		--download-dir $(DEPS_DIR)/downloads \
		--wakeup-sound "$(WAKE_SOUND_FILE)" \
		$(if $(filter 0,$(LISTEN_DURING_CHIME)),,--listen-during-wake-sound) \
		$(if $(DEBUG),--debug)

# --- ESP32 satellites: the Home Assistant Voice Preview Edition -------------
#
# esphome/voice-pe.yaml is Alfred's firmware for it: the official Voice PE
# configuration, pinned, with Wi-Fi, an API encryption key and the "hey
# alfred" microWakeWord model as its only wake word.
#
#   make voice-pe-install   # ESPHome (pinned) in a virtualenv in .deps/esphome
#   make voice-pe-config    # validate the configuration
#   make voice-pe-compile   # build the firmware (no device needed; the first build downloads its toolchain)
#   make voice-pe-flash     # flash it: DEVICE=/dev/ttyACM0 over USB-C the first time, then over Wi-Fi

.PHONY: voice-pe-install voice-pe-model voice-pe-check voice-pe-config voice-pe-compile voice-pe-flash

# Pinned; its own Python dependencies are version ranges, so the install
# isn't fully frozen.
ESPHOME_VERSION := 2026.11.2
ESPHOME_VENV := $(DEPS_DIR)/esphome
ESPHOME := $(ESPHOME_VENV)/bin/esphome
VOICE_PE := esphome/voice-pe.yaml
# The trained microWakeWord model (trainwakeword/train-microwakeword.py).
MWW_MODEL_DIR ?= $(CURDIR)/../trainwakeword/models
# Where to flash: a serial port for the first flash, else the device's
# address (ESPHome finds it by name otherwise).
DEVICE ?=

voice-pe-install:
	@py=$$(for v in python3.15 python3.14 python3.13 python3.12 python3; do \
		if command -v $$v >/dev/null && $$v -c 'import sys; sys.exit(not (3, 12) <= sys.version_info[:2] < (3, 16))'; then \
			command -v $$v; break; \
		fi; \
	done); \
	if [ -z "$$py" ]; then echo "ESPHome needs Python 3.12-3.15"; exit 1; fi; \
	"$$py" -m venv $(ESPHOME_VENV) && $(ESPHOME_VENV)/bin/pip install -q "esphome==$(ESPHOME_VERSION)"
	@echo "ESPHome $(ESPHOME_VERSION) installed in $(ESPHOME_VENV)"

# The wake word model, copied next to the configuration from MWW_MODEL_DIR
# when that has one (else a model put into esphome/ by hand is used).
# Compared by content, not time: a model older than the last copy counts too.
voice-pe-model:
	@if [ -f "$(MWW_MODEL_DIR)/hey_alfred.json" ] || [ -f "$(MWW_MODEL_DIR)/hey_alfred.tflite" ]; then \
		for f in hey_alfred.json hey_alfred.tflite; do \
			if [ ! -f "$(MWW_MODEL_DIR)/$$f" ]; then echo "$(MWW_MODEL_DIR) has no $$f: it needs both hey_alfred.json and hey_alfred.tflite."; exit 1; fi; \
		done; \
		for f in hey_alfred.json hey_alfred.tflite; do \
			cmp -s "$(MWW_MODEL_DIR)/$$f" esphome/$$f || { echo "cp $(MWW_MODEL_DIR)/$$f esphome/$$f"; cp "$(MWW_MODEL_DIR)/$$f" esphome/$$f; } || exit 1; \
		done; \
	fi
	@if [ ! -f esphome/hey_alfred.json ] || [ ! -f esphome/hey_alfred.tflite ]; then \
		echo "No microWakeWord model in $(MWW_MODEL_DIR) or esphome/: train one (trainwakeword/train-microwakeword.py) or set MWW_MODEL_DIR."; exit 1; \
	fi

esphome/secrets.yaml:
	@echo "Create it from the example and fill it in: install -m 600 esphome/secrets.yaml.example esphome/secrets.yaml"; exit 1

# What every ESPHome target needs.
voice-pe-check: voice-pe-model esphome/secrets.yaml
	@if [ ! -x "$(ESPHOME)" ]; then echo "Run make voice-pe-install first."; exit 1; fi
	@v=$$($(ESPHOME) version | sed 's/^Version: //'); if [ "$$v" != "$(ESPHOME_VERSION)" ]; then \
		echo "ESPHome $$v is installed, this needs $(ESPHOME_VERSION): run make voice-pe-install."; exit 1; \
	fi

# Quiet when it's valid; ESPHome's report when it isn't (its secrets are
# hidden only by terminal escape codes: don't paste it anywhere).
voice-pe-config: voice-pe-check
	@if $(ESPHOME) config $(VOICE_PE) > /dev/null 2>&1; then echo "$(VOICE_PE) is valid"; else $(ESPHOME) config $(VOICE_PE); fi

voice-pe-compile: voice-pe-check
	$(ESPHOME) compile $(VOICE_PE)

voice-pe-flash: voice-pe-check
	$(ESPHOME) run $(VOICE_PE) $(if $(DEVICE),--device $(DEVICE))
