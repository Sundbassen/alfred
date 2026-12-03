#!/usr/bin/env python3
"""
Train a "hey alfred" wake word for microWakeWord, the on-device wake word of
ESP32 satellites (the Home Assistant Voice Preview Edition) running ESPHome.

A scripted version of microWakeWord's training notebook
(github.com/kahrendt/microWakeWord, Apache-2.0), in stages that each skip
when their output exists, so a run can be resumed:

  1. samples:   synthetic "hey alfred" clips with piper-sample-generator
                (run with the openWakeWord training venv's python), plus your
                reviewed recordings (backend/.recordings/validated)
  2. augment:   background noise and room impulse responses for augmentation
                (MIT RIRs, part of AudioSet, FMA; mixed licenses: models
                trained with them are for non-commercial personal use)
  3. features:  augmented spectrograms of the samples (training, validation,
                testing), and of your own negatives
                (backend/.recordings/negative)
  4. negatives: microWakeWord's pre-generated negative spectrograms (speech,
                dinner party, no speech; several GB from Hugging Face)
  5. train:     trains the model (mixednet, as in the notebook), quantizes it
                and converts it to a streaming model
  6. export:    hey_alfred.tflite and the hey_alfred.json manifest that
                ESPHome's micro_wake_word loads

Setup (a venv of its own: TensorFlow, numpy 2 and microWakeWord's pins clash
with openWakeWord's):

    python3.11 -m venv microvenv && . microvenv/bin/activate
    pip install -r requirements-microwakeword.txt

Usage:

    ./train-microwakeword.py --output ./models            # full run: hours on a GPU
    ./train-microwakeword.py --output ./models --smoke    # a few minutes: checks the pipeline
    ./evaluate-microwakeword.py models/hey_alfred.json    # on your recordings

The smoke run uses tiny sample counts, a few hundred training steps and only
your own negatives (no big downloads): its model works poorly, it's only for
checking that every stage runs.
"""

import argparse
import json
import logging
import os
import shutil
import subprocess
import sys
import urllib.request
import wave
import zipfile
from pathlib import Path

import numpy as np
import yaml

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(levelname)s] %(message)s", datefmt="%H:%M:%S")
log = logging.getLogger("train-microwakeword")

HERE = Path(__file__).resolve().parent
RECORDINGS = HERE.parent / "backend" / ".recordings"

# Pre-generated negative spectrograms for microWakeWord (Hugging Face).
NEGATIVES_URL = "https://huggingface.co/datasets/kahrendt/microwakeword/resolve/main/"
NEGATIVE_SETS = ["speech", "dinner_party", "no_speech", "dinner_party_eval"]

# Augmentation sources (as in the notebook).
AUDIOSET_URL = "https://huggingface.co/datasets/agkphysics/AudioSet/resolve/main/data/bal_train09.tar"
FMA_URL = "https://huggingface.co/datasets/mchl914/fma_xsmall/resolve/main/fma_xs.zip"


def run(cmd: list, **kw) -> None:
    log.info("$ %s", " ".join(str(c) for c in cmd))
    subprocess.run([str(c) for c in cmd], check=True, **kw)


def download(url: str, dest: Path) -> None:
    if dest.exists():
        return
    log.info("Downloading %s", url)
    tmp = dest.with_suffix(dest.suffix + ".part")
    urllib.request.urlretrieve(url, tmp)
    tmp.rename(dest)


def write_wav16k(path: Path, audio: np.ndarray) -> None:
    with wave.open(str(path), "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(16000)
        w.writeframes(np.clip(audio * 32767, -32768, 32767).astype(np.int16).tobytes())


def to_16k_wavs(sources: list, out: Path) -> int:
    """Copies the WAV clips under sources to out as 16 kHz mono 16-bit."""
    import librosa

    out.mkdir(parents=True, exist_ok=True)
    n = 0
    for src in sources:
        for f in sorted(Path(src).glob("**/*.wav")):
            audio, _ = librosa.load(str(f), sr=16000, mono=True)
            write_wav16k(out / f"{Path(src).name}_{f.stem}.wav", audio)
            n += 1
    return n


# ---------------------------------------------------------------------------
# Stages
# ---------------------------------------------------------------------------

def stage_samples(work: Path, args) -> Path:
    out = work / "samples"
    done = out / ".done"
    if done.exists():
        return out
    out.mkdir(parents=True, exist_ok=True)
    run([args.piper_python, HERE / "piper-sample-generator" / "generate_samples.py", args.phrase,
         "--max-samples", args.samples, "--batch-size", min(args.samples, 100),
         "--output-dir", out])
    if args.custom_samples and Path(args.custom_samples).exists():
        n = to_16k_wavs([args.custom_samples], out)
        log.info("Added %d of your recordings as positive samples", n)
    done.touch()
    return out


def stage_augment(work: Path, args) -> dict:
    """Background and impulse response clips for augmentation."""
    from huggingface_hub import snapshot_download

    rirs = work / "mit_rirs"
    if not (rirs / ".done").exists():
        log.info("Downloading MIT room impulse responses")
        # The WAV files as they are: going through datasets would need
        # torchcodec (and torch) to decode them.
        snapshot_download(repo_id="davidscripka/MIT_environmental_impulse_responses", repo_type="dataset",
                          allow_patterns="16khz/*", local_dir=str(work / "mit_rirs_download"))
        rirs.mkdir(parents=True, exist_ok=True)
        for f in (work / "mit_rirs_download" / "16khz").glob("*.wav"):
            shutil.move(str(f), rirs / f.name)
        shutil.rmtree(work / "mit_rirs_download", ignore_errors=True)
        (rirs / ".done").touch()
    backgrounds = []
    if args.smoke:
        # Synthetic noise instead of the large background sets.
        noise = work / "noise_16k"
        if not noise.exists():
            noise.mkdir(parents=True)
            rng = np.random.default_rng(1)
            for i in range(20):
                write_wav16k(noise / f"noise_{i}.wav", rng.normal(0, 0.05, 16000 * 5))
        backgrounds.append(str(noise))
    else:
        audioset = work / "audioset_16k"
        if not audioset.exists():
            tar = work / "bal_train09.tar"
            download(AUDIOSET_URL, tar)
            run(["tar", "-xf", tar, "-C", work])
            converted = to_flac_16k(work / "audio", audioset)
            log.info("Converted %d AudioSet clips", converted)
        fma = work / "fma_16k"
        if not fma.exists():
            zf = work / "fma_xs.zip"
            download(FMA_URL, zf)
            with zipfile.ZipFile(zf) as z:
                z.extractall(work / "fma")
            converted = to_flac_16k(work / "fma", fma, pattern="**/*.mp3")
            log.info("Converted %d FMA clips", converted)
        backgrounds += [str(audioset), str(fma)]
    return {"impulses": [str(rirs)], "backgrounds": backgrounds}


def to_flac_16k(src: Path, out: Path, pattern: str = "**/*.flac") -> int:
    """Converts audio files under src to 16 kHz WAVs in out."""
    import librosa

    out.mkdir(parents=True, exist_ok=True)
    n = 0
    for f in sorted(src.glob(pattern)):
        try:
            audio, _ = librosa.load(str(f), sr=16000, mono=True)
        except Exception as e:  # a broken file in the archive
            log.warning("Skipping %s: %s", f, e)
            continue
        write_wav16k(out / (f.stem + ".wav"), audio)
        n += 1
    return n


def stage_features(work: Path, samples: Path, aug: dict, args) -> list:
    """Augmented spectrograms of the samples, and of your negatives."""
    from mmap_ninja.ragged import RaggedMmap
    from microwakeword.audio.augmentation import Augmentation
    from microwakeword.audio.clips import Clips
    from microwakeword.audio.spectrograms import SpectrogramGeneration

    augmenter = Augmentation(
        augmentation_duration_s=3.2,
        augmentation_probabilities={
            "SevenBandParametricEQ": 0.1, "TanhDistortion": 0.1, "PitchShift": 0.1, "BandStopFilter": 0.1,
            "AddColorNoise": 0.1, "AddBackgroundNoise": 0.75, "Gain": 1.0, "RIR": 0.5,
        },
        impulse_paths=aug["impulses"],
        background_paths=aug["backgrounds"],
        background_min_snr_db=-5, background_max_snr_db=10,
        min_jitter_s=0.195, max_jitter_s=0.205,
    )

    def spectrograms(clips_dir: Path, out: Path, name: str) -> None:
        if (out / ".done").exists():
            return
        clips = Clips(input_directory=str(clips_dir), file_pattern="*.wav", max_clip_duration_s=None,
                      remove_silence=False, random_split_seed=10, split_count=0.1)
        for split, split_name, repeat, slide in [("training", "train", 2, 10), ("validation", "validation", 1, 10),
                                                 ("testing", "test", 1, 1)]:
            gen = SpectrogramGeneration(clips=clips, augmenter=augmenter, slide_frames=slide, step_ms=10)
            (out / split).mkdir(parents=True, exist_ok=True)  # mmap_ninja makes only the last directory
            RaggedMmap.from_generator(out_dir=str(out / split / f"{name}_mmap"),
                                      sample_generator=gen.spectrogram_generator(split=split_name, repeat=repeat),
                                      batch_size=100, verbose=True)
        (out / ".done").touch()

    features = []
    positives = work / "features_positive"
    spectrograms(samples, positives, "wakeword")
    features.append({"features_dir": str(positives), "sampling_weight": 2.0, "penalty_weight": 1.0,
                     "truth": True, "truncation_strategy": "truncate_start", "type": "mmap"})

    if args.custom_negatives and Path(args.custom_negatives).exists() and any(Path(args.custom_negatives).glob("**/*.wav")):
        clips16 = work / "custom_negatives_16k"
        if not clips16.exists():
            to_16k_wavs([args.custom_negatives], clips16)
        negatives = work / "features_custom_negative"
        spectrograms(clips16, negatives, "negative")
        features.append({"features_dir": str(negatives), "sampling_weight": 5.0, "penalty_weight": 2.0,
                         "truth": False, "truncation_strategy": "random", "type": "mmap"})
    elif args.smoke:
        # Some negative set is needed: the synthetic noise.
        negatives = work / "features_noise_negative"
        spectrograms(Path(aug["backgrounds"][0]), negatives, "negative")
        features.append({"features_dir": str(negatives), "sampling_weight": 5.0, "penalty_weight": 1.0,
                         "truth": False, "truncation_strategy": "random", "type": "mmap"})
    return features


def stage_negatives(work: Path, args) -> list:
    """microWakeWord's pre-generated negative spectrograms."""
    if args.smoke:
        return []
    out = work / "negative_datasets"
    out.mkdir(parents=True, exist_ok=True)
    for name in NEGATIVE_SETS:
        if (out / name).exists():
            continue
        zf = out / f"{name}.zip"
        download(NEGATIVES_URL + f"{name}.zip", zf)
        with zipfile.ZipFile(zf) as z:
            z.extractall(out)
        zf.unlink()
    weights = {"speech": 10.0, "dinner_party": 10.0, "no_speech": 5.0}
    sets = [{"features_dir": str(out / n), "sampling_weight": w, "penalty_weight": 1.0, "truth": False,
             "truncation_strategy": "random", "type": "mmap"} for n, w in weights.items()]
    sets.append({"features_dir": str(out / "dinner_party_eval"), "sampling_weight": 0.0, "penalty_weight": 1.0,
                 "truth": False, "truncation_strategy": "split", "type": "mmap"})  # validation and testing only
    return sets


def stage_train(work: Path, features: list, args) -> Path:
    train_dir = work / "trained"
    config = {
        "window_step_ms": 10,
        "train_dir": str(train_dir),
        "features": features,
        "training_steps": [args.steps],
        "positive_class_weight": [1],
        "negative_class_weight": [20],
        "learning_rates": [0.001],
        "batch_size": 128,
        "time_mask_max_size": [0], "time_mask_count": [0],
        "freq_mask_max_size": [0], "freq_mask_count": [0],
        "eval_step_interval": min(500, max(args.steps // 2, 1)),
        "clip_duration_ms": 1500,
        "target_minimization": 0.9,
        "minimization_metric": None,
        "maximization_metric": "average_viable_recall",
    }
    cfg = work / "training_parameters.yaml"
    cfg.write_text(yaml.dump(config))
    run([sys.executable, "-m", "microwakeword.model_train_eval",
         "--training_config", cfg, "--train", 1, "--restore_checkpoint", 1,
         "--test_tf_nonstreaming", 0, "--test_tflite_nonstreaming", 0, "--test_tflite_nonstreaming_quantized", 0,
         "--test_tflite_streaming", 0, "--test_tflite_streaming_quantized", 1,
         "--use_weights", "best_weights",
         "mixednet", "--pointwise_filters", "64,64,64,64", "--repeat_in_block", "1, 1, 1, 1",
         "--mixconv_kernel_sizes", "[5], [7,11], [9,15], [23]", "--residual_connection", "0,0,0,0",
         "--first_conv_filters", 32, "--first_conv_kernel_size", 5, "--stride", 3])
    model = train_dir / "tflite_stream_state_internal_quant" / "stream_state_internal_quant.tflite"
    if not model.exists():
        raise SystemExit(f"training finished without {model}")
    return model


def stage_export(model: Path, args) -> Path:
    out = Path(args.output)
    out.mkdir(parents=True, exist_ok=True)
    name = args.phrase.strip().lower().replace(" ", "_")
    shutil.copy(model, out / f"{name}.tflite")
    manifest = {
        "type": "micro",
        "wake_word": args.phrase.strip().title(),
        "author": "Alfred (trainwakeword/train-microwakeword.py)",
        "website": "https://github.com/Sundbassen/alfred",
        "model": f"{name}.tflite",
        "trained_languages": ["en"],
        "version": 2,
        "micro": {
            # Tune it with evaluate-microwakeword.py on your recordings.
            "probability_cutoff": args.cutoff,
            "feature_step_size": 10,
            "sliding_window_size": 5,
            "tensor_arena_size": 30000,
            "minimum_esphome_version": "2024.7.0",
        },
    }
    path = out / f"{name}.json"
    path.write_text(json.dumps(manifest, indent=2) + "\n")
    log.info("Wrote %s and %s", out / manifest["model"], path)
    return path


def main() -> None:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--phrase", default="hey alfred")
    p.add_argument("--output", default=str(HERE / "models"), help="where hey_alfred.tflite and .json go")
    p.add_argument("--work", default=str(HERE / "microwakeword-work"), help="working directory (large)")
    p.add_argument("--samples", type=int, default=20000, help="synthetic positive samples")
    p.add_argument("--steps", type=int, default=20000, help="training steps")
    p.add_argument("--cutoff", type=float, default=0.97, help="probability_cutoff written to the manifest")
    p.add_argument("--custom-samples", default=str(RECORDINGS / "validated"), help="your reviewed wake word clips")
    p.add_argument("--custom-negatives", default=str(RECORDINGS / "negative"), help="your false triggers")
    p.add_argument("--piper-python", default=str(HERE / "pythonvenv" / "bin" / "python"),
                   help="python with piper-sample-generator's dependencies (the openWakeWord venv)")
    p.add_argument("--smoke", action="store_true", help="a tiny run that checks the pipeline (minutes)")
    args = p.parse_args()

    work = Path(args.work)
    if args.smoke:
        args.samples, args.steps = min(args.samples, 50), min(args.steps, 200)
        work = work.with_name(work.name + "-smoke")
    work.mkdir(parents=True, exist_ok=True)
    os.chdir(work)  # microWakeWord writes some files to the current directory

    samples = stage_samples(work, args)
    aug = stage_augment(work, args)
    features = stage_features(work, samples, aug, args)
    features += stage_negatives(work, args)
    model = stage_train(work, features, args)
    stage_export(model, args)


if __name__ == "__main__":
    main()
