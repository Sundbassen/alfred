#!/usr/bin/env python3
"""
Measure a microWakeWord model on recordings, before flashing it: detection
rate on clips of the wake word and false triggers per hour on everything
else, at each probability cutoff. The same idea as `make wakestats` in
backend/ (#3), for the on-device model.

It detects like ESPHome's micro_wake_word: the model's probabilities are
averaged over the manifest's sliding_window_size, a detection is an average
above the cutoff, and after one the detector waits until the probability
was below the cutoff for 100 feature slices, a second (not necessarily in a
row), before it can detect again. Each wake word clip gets a second of silence at
the end: the model fires a moment after the word, and saved clips end with
it.

Run it in the microWakeWord venv (see train-microwakeword.py):

    ./evaluate-microwakeword.py models/hey_alfred.json
    ./evaluate-microwakeword.py models/hey_alfred.json \\
        --positives ../backend/.recordings/validated \\
        --negatives ../backend/.recordings/negative ../backend/.recordings/commands

Clips from the laptop's microphone sound different from a Voice PE's (its
XMOS chip cleans the audio up): measure again on clips from the device.
"""

import argparse
import json
from collections import deque
from pathlib import Path

import numpy as np

HERE = Path(__file__).resolve().parent
RECORDINGS = HERE.parent / "backend" / ".recordings"
CUTOFFS = [0.5, 0.7, 0.8, 0.9, 0.95, 0.97, 0.99]


def load(path: Path) -> np.ndarray:
    """A clip as 16 kHz mono int16."""
    import librosa

    audio, _ = librosa.load(str(path), sr=16000, mono=True)
    return np.clip(audio * 32767, -32768, 32767).astype(np.int16)


# ESPHome's MIN_SLICES_BEFORE_DETECTION (streaming_model.h).
COOLDOWN_SLICES = 100


def detections(probabilities, window: int, cutoff: float, stride: int) -> int:
    """How many times ESPHome would detect the wake word (streaming_model.cpp,
    micro_wake_word.cpp), slice by slice and in its integers: probabilities
    are the model's raw uint8 outputs, the cutoff is int(cutoff * 255) as
    ESPHome quantizes it. The model gives one probability per stride feature
    slices. A new probability is checked (the window's sum against the
    cutoff) on the first slice the detector isn't cooling down. After a
    detection the window is zeroed and the detector waits COOLDOWN_SLICES
    slices in which the latest probability (0 right after the detection) was
    below the cutoff; an above-cutoff one doesn't reset the count, and the
    window keeps filling meanwhile."""
    cut = int(cutoff * 255)
    count, ignore, pending, latest = 0, 0, False, 0  # ignore < 0: slices still to wait
    recent = deque([0] * window, maxlen=window)
    for p in probabilities:
        for step in range(stride):
            if step == stride - 1:  # the slice that runs the model
                latest = int(p)
                recent.append(latest)
                pending = True
            if latest < cut:
                ignore = min(ignore + 1, 0)
            if pending and ignore >= 0:
                pending = False
                if sum(recent) > cut * window:
                    count += 1
                    recent.extend([0] * window)
                    latest, ignore = 0, -COOLDOWN_SLICES
    return count


def clips(dirs) -> list:
    return sorted(f for d in dirs if Path(d).exists() for f in Path(d).glob("**/*.wav"))


def main() -> None:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("manifest", help="the model's .json (its .tflite next to it)")
    p.add_argument("--positives", nargs="*", default=[str(RECORDINGS / "validated")], help="clips of the wake word")
    p.add_argument("--negatives", nargs="*", default=[str(RECORDINGS / "negative"), str(RECORDINGS / "commands")],
                   help="clips without the wake word (false triggers, commands, background)")
    args = p.parse_args()

    from microwakeword.inference import Model

    manifest_path = Path(args.manifest)
    manifest = json.loads(manifest_path.read_text())
    micro = manifest["micro"]
    tflite = str(manifest_path.parent / manifest["model"])
    window = micro["sliding_window_size"]
    model = Model(tflite)
    stride = model.stride  # feature slices per probability
    # Back from the dequantized probabilities to the uint8 outputs ESPHome sees.
    scale, zero_point = model.output_details[0]["quantization"] if model.is_quantized_model else (1 / 255, 0)

    def predict(audio: np.ndarray) -> list:
        # A fresh model per clip: its streaming state would carry over.
        probabilities = Model(tflite).predict_clip(audio, step_ms=micro["feature_step_size"])
        return [int(round(float(p) / scale)) + zero_point for p in probabilities]

    silence = np.zeros(16000, dtype=np.int16)
    positives = [predict(np.concatenate([load(f), silence])) for f in clips(args.positives)]
    negatives, seconds = [], 0.0
    for f in clips(args.negatives):
        audio = load(f)
        seconds += len(audio) / 16000
        negatives.append(predict(audio))
    hours = seconds / 3600

    print(f"{manifest['wake_word']}: {len(positives)} wake word clips, "
          f"{len(negatives)} other clips ({hours * 60:.1f} min); manifest cutoff {micro['probability_cutoff']}")
    print(f"{'cutoff':>7}  {'detected':>9}  {'false triggers':>14}  {'per hour':>9}")
    for cutoff in CUTOFFS:
        detected = sum(detections(pr, window, cutoff, stride) > 0 for pr in positives)
        false = sum(detections(pr, window, cutoff, stride) for pr in negatives)
        rate = f"{detected / len(positives):.0%}" if positives else "-"
        per_hour = f"{false / hours:.1f}" if hours else "-"
        print(f"{cutoff:>7}  {rate:>9}  {false:>14}  {per_hour:>9}")
    if hours < 1:
        print("\nLess than an hour of other audio: false triggers per hour are a rough guess. "
              "Record some background (TV, talking) to measure them.")


if __name__ == "__main__":
    main()
