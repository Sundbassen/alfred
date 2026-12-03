#!/usr/bin/env python3
"""
Measure a microWakeWord model on recordings, before flashing it: detection
rate on clips of the wake word and false triggers per hour on everything
else, at each probability cutoff. The same idea as `make wakestats` in
backend/ (#3), for the on-device model.

It detects like ESPHome's micro_wake_word: the model's probabilities are
averaged over the manifest's sliding_window_size, and a detection is an
average at or above the cutoff (then the window starts over).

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


def detections(probabilities, window: int, cutoff: float) -> int:
    """How many times ESPHome would detect the wake word."""
    count, recent = 0, []
    for p in probabilities:
        recent.append(float(p))
        if len(recent) > window:
            recent.pop(0)
        if len(recent) == window and sum(recent) / window >= cutoff:
            count += 1
            recent = []  # the detector starts over after a detection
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
    model = Model(str(manifest_path.parent / manifest["model"]))
    window = micro["sliding_window_size"]

    def predict(f: Path):
        return model.predict_clip(load(f), step_ms=micro["feature_step_size"])

    positives = [predict(f) for f in clips(args.positives)]
    negative_files = clips(args.negatives)
    negatives = [predict(f) for f in negative_files]
    hours = sum(len(load(f)) for f in negative_files) / 16000 / 3600

    print(f"{manifest['wake_word']}: {len(positives)} wake word clips, "
          f"{len(negatives)} other clips ({hours * 60:.1f} min); manifest cutoff {micro['probability_cutoff']}")
    print(f"{'cutoff':>7}  {'detected':>9}  {'false triggers':>14}  {'per hour':>9}")
    for cutoff in CUTOFFS:
        detected = sum(detections(pr, window, cutoff) > 0 for pr in positives)
        false = sum(detections(pr, window, cutoff) for pr in negatives)
        rate = f"{detected / len(positives):.0%}" if positives else "-"
        per_hour = f"{false / hours:.1f}" if hours else "-"
        print(f"{cutoff:>7}  {rate:>9}  {false:>14}  {per_hour:>9}")
    if hours < 1:
        print("\nLess than an hour of other audio: false triggers per hour are a rough guess. "
              "Record some background (TV, talking) to measure them.")


if __name__ == "__main__":
    main()
