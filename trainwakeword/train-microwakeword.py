#!/usr/bin/env python3
"""
Train a "hey alfred" wake word for microWakeWord, the on-device wake word of
ESP32 satellites (the Home Assistant Voice Preview Edition) running ESPHome.

A scripted version of microWakeWord's training notebook
(github.com/kahrendt/microWakeWord, Apache-2.0), in stages. Each stage
builds into a temporary directory and renames it when complete, so an
interrupted run resumes at the stage where it stopped (an interrupted
training starts over):

  1. samples:   synthetic "hey alfred" clips with piper-sample-generator
                (run with the openWakeWord training venv's python), plus your
                reviewed recordings (backend/.recordings/validated)
  2. augment:   room impulse responses (MIT) and background audio (part of
                AudioSet, FMA) for augmentation
  3. features:  augmented spectrograms of the samples (training, validation,
                testing), and of your own negatives
                (backend/.recordings/negative)
  4. negatives: microWakeWord's pre-generated negative spectrograms (speech,
                dinner party, no speech; several GB from Hugging Face)
  5. train:     trains the model (mixednet, as in the notebook), quantizes it
                and converts it to a streaming model; skipped when a trained
                model exists (--retrain trains again)
  6. export:    hey_alfred.tflite and the hey_alfred.json manifest that
                ESPHome's micro_wake_word loads

The augmentation data and microWakeWord's negative sets have mixed licenses
(some non-commercial), so a model trained with them is for non-commercial
personal use.

Setup, after the openWakeWord setup in this directory (it provides
pythonvenv and piper-sample-generator), in a venv of its own (TensorFlow,
numpy 2 and microWakeWord's pins clash with openWakeWord's):

    python3.11 -m venv microvenv && . microvenv/bin/activate
    pip install -r requirements-microwakeword.txt

TensorFlow trains on the GPU when CUDA and cuDNN are installed on the system
in versions it supports; the script says which GPUs it found.

Usage:

    ./train-microwakeword.py                              # full run: hours on a GPU, into ./models
    ./train-microwakeword.py --smoke                      # minutes: checks every stage, into ./models-smoke
    ./evaluate-microwakeword.py models/hey_alfred.json    # on your recordings

The smoke run uses tiny sample counts, a few hundred training steps and only
your own negatives (no big downloads): its model works poorly, it's only for
checking that every stage runs.
"""

import argparse
import io
import json
import logging
import shutil
import subprocess
import sys
import wave
import zipfile
from pathlib import Path

import numpy as np
import yaml

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(levelname)s] %(message)s", datefmt="%H:%M:%S")
log = logging.getLogger("train-microwakeword")

HERE = Path(__file__).resolve().parent
RECORDINGS = HERE.parent / "backend" / ".recordings"

# Hugging Face datasets.
RIR_REPO = "davidscripka/MIT_environmental_impulse_responses"
AUDIOSET_REPO = "agkphysics/AudioSet"  # Parquet shards of 500 ten-second clips
AUDIOSET_SHARDS = 2  # ~1000 clips, ~2.8 hours of background audio
FMA_REPO, FMA_FILE = "mchl914/fma_xsmall", "fma_xs.zip"
NEGATIVES_REPO = "kahrendt/microwakeword"  # pre-generated negative spectrograms
NEGATIVE_SETS = ["speech", "dinner_party", "no_speech", "dinner_party_eval"]

# The model, as in the notebook (part of the training's stamp).
MODEL_ARGS = ["--use_weights", "best_weights",
              "mixednet", "--pointwise_filters", "64,64,64,64", "--repeat_in_block", "1, 1, 1, 1",
              "--mixconv_kernel_sizes", "[5], [7,11], [9,15], [23]", "--residual_connection", "0,0,0,0",
              "--first_conv_filters", 32, "--first_conv_kernel_size", 5, "--stride", 3]

# microWakeWord splits clips into training, validation and testing; fewer
# clips than this can't be split.
MIN_CLIPS = 6


def run(cmd: list, **kw) -> None:
    log.info("$ %s", " ".join(str(c) for c in cmd))
    subprocess.run([str(c) for c in cmd], check=True, **kw)


def build(target: Path, make, inputs=None) -> Path:
    """Builds target with make(tmp) into a temporary directory, renamed to
    target when complete. An existing target is kept (resume), unless the
    inputs it was built from (a JSON-able description, stamped into it)
    changed: then it's built again."""
    stamp = json.dumps(inputs, sort_keys=True, default=str)
    if target.exists():
        built = (target / ".inputs").read_text() if (target / ".inputs").exists() else "null"
        if built == stamp:
            log.info("Using %s (built earlier)", target)
            return target
        log.info("Building %s again: its inputs changed", target)
        shutil.rmtree(target)
    tmp = target.with_name(target.name + ".part")
    shutil.rmtree(tmp, ignore_errors=True)  # an interrupted earlier attempt
    tmp.mkdir(parents=True)
    make(tmp)
    (tmp / ".inputs").write_text(stamp)
    tmp.rename(target)
    return target


def listing(files) -> list:
    """Files as inputs for build: name, size and time, so new or changed
    clips rebuild what's made from them."""
    return [(str(f), f.stat().st_size, int(f.stat().st_mtime)) for f in files]


def stamp_of(directory) -> str:
    """What a directory made by build was built from (its stamp), so what's
    made from it is built again when that changes; its path if it has none."""
    stamp = Path(directory) / ".inputs"
    return stamp.read_text() if stamp.exists() else str(directory)


def hf_download(repo: str, filename: str, dest: Path) -> Path:
    """A file from a Hugging Face dataset (resumable, with progress)."""
    from huggingface_hub import hf_hub_download

    log.info("Downloading %s from %s", filename, repo)
    return Path(hf_hub_download(repo_id=repo, filename=filename, repo_type="dataset", local_dir=str(dest)))


def write_wav16k(path: Path, audio: np.ndarray) -> None:
    with wave.open(str(path), "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(16000)
        w.writeframes(np.clip(audio * 32767, -32768, 32767).astype(np.int16).tobytes())


def convert_clip(src, dest: Path) -> bool:
    """Writes one audio file (a path or file object) as a 16 kHz mono 16-bit
    WAV; False if it can't be read."""
    import librosa

    try:
        audio, _ = librosa.load(src, sr=16000, mono=True)
    except Exception as e:  # a broken file
        log.warning("Skipping %s: %s", getattr(src, "name", src), e)
        return False
    write_wav16k(dest, audio)
    return True


def convert_16k(files, out: Path, prefix: str = "") -> int:
    """Writes the audio files as 16 kHz WAVs into out, skipping files that
    can't be read."""
    return sum(convert_clip(str(f), out / f"{prefix}{Path(f).stem}.wav") for f in files)


def wavs(directory) -> list:
    return sorted(Path(directory).glob("**/*.wav")) if directory and Path(directory).exists() else []


def check_prerequisites(args) -> None:
    problems = []
    if not args.piper_python.exists():
        problems.append(f"no python for piper-sample-generator at {args.piper_python} "
                        "(set up the openWakeWord environment first, see the README, or pass --piper-python)")
    if not (HERE / "piper-sample-generator" / "generate_samples.py").exists():
        problems.append("no piper-sample-generator/generate_samples.py (the openWakeWord setup clones it)")
    try:
        import microwakeword.audio.clips  # noqa: F401
    except ImportError as e:
        problems.append(f"microWakeWord isn't installed ({e}): pip install -r requirements-microwakeword.txt")
    for p in problems:
        log.error("%s", p)
    if problems:
        sys.exit(1)


# ---------------------------------------------------------------------------
# Stages
# ---------------------------------------------------------------------------

def stage_samples(work: Path, args) -> tuple:
    """Synthetic samples, and your recordings (16 kHz), each a directory;
    the second is None without enough of them."""
    def make(out: Path) -> None:
        run([args.piper_python, HERE / "piper-sample-generator" / "generate_samples.py", args.phrase,
             "--max-samples", args.samples, "--batch-size", min(args.samples, 100), "--output-dir", out])

    synthetic = build(work / "samples", make, {"phrase": args.phrase, "samples": args.samples})
    clips = wavs(args.custom_samples)
    if not clips:
        log.warning("No reviewed recordings at %s: training on synthetic samples only", args.custom_samples)
        return synthetic, None
    custom = build(work / "custom_samples_16k", lambda out: convert_16k(clips, out), listing(clips))
    if len(wavs(custom)) < MIN_CLIPS:
        log.info("Only %d of your recordings: at least %d are needed to use them", len(wavs(custom)), MIN_CLIPS)
        return synthetic, None
    return synthetic, custom


def stage_augment(work: Path, args) -> dict:
    """Room impulse responses and background audio for augmentation."""
    from huggingface_hub import snapshot_download

    def rirs(out: Path) -> None:
        log.info("Downloading MIT room impulse responses")
        # The WAV files as they are: going through datasets would need
        # torchcodec (and torch) to decode them.
        snapshot_download(repo_id=RIR_REPO, repo_type="dataset", allow_patterns="16khz/*", local_dir=str(out / "dl"))
        for f in (out / "dl" / "16khz").glob("*.wav"):
            shutil.move(str(f), out / f.name)
        shutil.rmtree(out / "dl")

    impulses = build(work / "mit_rirs", rirs)
    if args.smoke:
        def noise(out: Path) -> None:  # synthetic noise instead of the large sets
            rng = np.random.default_rng(1)
            for i in range(20):
                write_wav16k(out / f"noise_{i}.wav", rng.normal(0, 0.05, 16000 * 5))
        return {"impulses": [str(impulses)], "backgrounds": [str(build(work / "noise_16k", noise))]}

    def audioset(out: Path) -> None:
        import pyarrow.parquet as pq

        for shard in range(AUDIOSET_SHARDS):
            path = hf_download(AUDIOSET_REPO, f"data/bal_train/{shard:02d}.parquet", work / "downloads")
            n = 0
            for batch in pq.ParquetFile(path).iter_batches(batch_size=50, columns=["video_id", "audio"]):
                for row in batch.to_pylist():
                    n += convert_clip(io.BytesIO(row["audio"]["bytes"]), out / f"audioset_{row['video_id']}.wav")
            log.info("Converted %d AudioSet clips from shard %d", n, shard)
            path.unlink()

    def fma(out: Path) -> None:
        zf = hf_download(FMA_REPO, FMA_FILE, work / "downloads")
        with zipfile.ZipFile(zf) as z:
            z.extractall(work / "downloads" / "fma")
        log.info("Converted %d FMA clips", convert_16k(sorted((work / "downloads" / "fma").glob("**/*.mp3")), out))
        shutil.rmtree(work / "downloads" / "fma")
        zf.unlink()

    backgrounds = [build(work / "audioset_16k", audioset, {"shards": AUDIOSET_SHARDS}), build(work / "fma_16k", fma)]
    return {"impulses": [str(impulses)], "backgrounds": [str(b) for b in backgrounds]}


def stage_features(work: Path, samples: tuple, aug: dict, args) -> list:
    """Augmented spectrograms of the samples, and of your negatives."""
    from mmap_ninja.ragged import RaggedMmap
    from microwakeword.audio.augmentation import Augmentation
    from microwakeword.audio.clips import Clips
    from microwakeword.audio.spectrograms import SpectrogramGeneration

    # Part of the features' stamps: a change here builds them again.
    settings = {
        "augmentation": {
            "augmentation_duration_s": 3.2,
            "augmentation_probabilities": {
                "SevenBandParametricEQ": 0.1, "TanhDistortion": 0.1, "PitchShift": 0.1, "BandStopFilter": 0.1,
                "AddColorNoise": 0.1, "AddBackgroundNoise": 0.75, "Gain": 1.0, "RIR": 0.5,
            },
            "background_min_snr_db": -5, "background_max_snr_db": 10,
            "min_jitter_s": 0.195, "max_jitter_s": 0.205,
        },
        "clips": {"random_split_seed": 10, "split_count": 0.1},
        # (directory, split, repeat, slide_frames)
        "splits": [("training", "train", 2, 10), ("validation", "validation", 1, 10), ("testing", "test", 1, 1)],
        "step_ms": 10,
    }
    augmenter = Augmentation(impulse_paths=aug["impulses"], background_paths=aug["backgrounds"],
                             **settings["augmentation"])

    def spectrograms(clips_dir: Path, name: str):
        def make(out: Path) -> None:
            log.info("Generating spectrograms of %s", clips_dir)
            clips = Clips(input_directory=str(clips_dir), file_pattern="*.wav", max_clip_duration_s=None,
                          remove_silence=False, **settings["clips"])
            for split, split_name, repeat, slide in settings["splits"]:
                gen = SpectrogramGeneration(clips=clips, augmenter=augmenter, slide_frames=slide,
                                            step_ms=settings["step_ms"])
                (out / split).mkdir()  # mmap_ninja makes only the last directory
                RaggedMmap.from_generator(out_dir=str(out / split / f"{name}_mmap"),
                                          sample_generator=gen.spectrogram_generator(split=split_name, repeat=repeat),
                                          batch_size=100, verbose=True)
        return make

    synthetic, custom = samples

    def features_of(clips_dir: Path, target: str, name: str) -> str:
        # Rebuilt when the clips, the augmentation data or the settings changed.
        inputs = {"clips": stamp_of(clips_dir),
                  "augmentation": [stamp_of(d) for d in aug["impulses"] + aug["backgrounds"]],
                  "settings": settings}
        return str(build(work / target, spectrograms(clips_dir, name), inputs))

    features = [{"features_dir": features_of(synthetic, "features_positive", "wakeword"),
                 "sampling_weight": 2.0, "penalty_weight": 1.0, "truth": True,
                 "truncation_strategy": "truncate_start", "type": "mmap"}]
    if custom:
        # Your recordings as a set of their own, so a few dozen clips aren't
        # drowned out by thousands of synthetic ones.
        features.append({"features_dir": features_of(custom, "features_custom_positive", "wakeword"),
                         "sampling_weight": 1.0, "penalty_weight": 1.0, "truth": True,
                         "truncation_strategy": "truncate_start", "type": "mmap"})

    negatives = wavs(args.custom_negatives)
    if negatives:
        clips16 = build(work / "custom_negatives_16k", lambda out: convert_16k(negatives, out), listing(negatives))
        if len(wavs(clips16)) >= MIN_CLIPS:  # counted after conversion: broken files are skipped
            features.append({"features_dir": features_of(clips16, "features_custom_negative", "negative"),
                             "sampling_weight": 5.0, "penalty_weight": 2.0, "truth": False,
                             "truncation_strategy": "random", "type": "mmap"})
        else:
            log.info("Only %d of your negatives at %s: at least %d are needed to use them", len(wavs(clips16)),
                     args.custom_negatives, MIN_CLIPS)
    if args.smoke and not any(not f["truth"] for f in features):
        # Some negative set is needed: the synthetic noise.
        noise = Path(aug["backgrounds"][0])
        features.append({"features_dir": features_of(noise, "features_noise_negative", "negative"),
                         "sampling_weight": 5.0, "penalty_weight": 1.0, "truth": False,
                         "truncation_strategy": "random", "type": "mmap"})
    return features


def stage_negatives(work: Path, args) -> list:
    """microWakeWord's pre-generated negative spectrograms."""
    if args.smoke:
        return []
    dirs = {}
    for name in NEGATIVE_SETS:
        def extract(tmp: Path, name=name) -> None:
            zf = hf_download(NEGATIVES_REPO, f"{name}.zip", work / "downloads")
            with zipfile.ZipFile(zf) as z:
                z.extractall(tmp)  # its top-level folder is the set's name
            zf.unlink()

        dirs[name] = str(build(work / f"negative_{name}", extract) / name)
    weights = {"speech": 10.0, "dinner_party": 10.0, "no_speech": 5.0}
    sets = [{"features_dir": dirs[n], "sampling_weight": w, "penalty_weight": 1.0, "truth": False,
             "truncation_strategy": "random", "type": "mmap"} for n, w in weights.items()]
    sets.append({"features_dir": dirs["dinner_party_eval"], "sampling_weight": 0.0, "penalty_weight": 1.0,
                 "truth": False, "truncation_strategy": "split", "type": "mmap"})  # validation and testing only
    return sets


def log_gpus() -> None:
    import tensorflow as tf

    gpus = tf.config.list_physical_devices("GPU")
    if gpus:
        log.info("Training on %s", ", ".join(g.name for g in gpus))
    else:
        log.warning("TensorFlow found no GPU: training runs on the CPU, much slower. "
                    "Install CUDA and cuDNN in versions TensorFlow supports (see the README).")


def stage_train(work: Path, features: list, args) -> Path:
    train_dir = work / "trained"
    model = train_dir / "tflite_stream_state_internal_quant" / "stream_state_internal_quant.tflite"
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
    # The features' stamps say what they were made from.
    stamp = json.dumps({"config": config, "model": MODEL_ARGS,
                        "features": [stamp_of(f["features_dir"]) for f in features]}, sort_keys=True)
    trained = (train_dir / ".inputs").read_text() if (train_dir / ".inputs").exists() else None
    if model.exists() and not args.retrain and trained == stamp:
        log.info("Using the trained model in %s (--retrain trains again)", train_dir)
        return model
    if train_dir.exists():
        # microWakeWord would resume from its last checkpoint, made with
        # whatever features and settings it had: start over.
        if args.retrain:
            why = ""
        elif trained is None:
            why = ": the last training didn't finish"
        else:
            why = ": the features or settings changed"
        log.info("Training from scratch%s", why)
        shutil.rmtree(train_dir)
    log_gpus()
    cfg = work / "training_parameters.yaml"
    cfg.write_text(yaml.dump(config))
    run([sys.executable, "-m", "microwakeword.model_train_eval",
         "--training_config", cfg, "--train", 1, "--restore_checkpoint", 0,
         "--test_tf_nonstreaming", 0, "--test_tflite_nonstreaming", 0, "--test_tflite_nonstreaming_quantized", 0,
         "--test_tflite_streaming", 0, "--test_tflite_streaming_quantized", 1,
         *MODEL_ARGS],
        cwd=work)  # microWakeWord writes some files to the current directory
    if not model.exists():
        raise SystemExit(f"training finished without {model}")
    (train_dir / ".inputs").write_text(stamp)
    return model


def stage_export(model: Path, args) -> Path:
    out = args.output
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
    p.add_argument("--output", type=Path, help="where hey_alfred.tflite and .json go (default ./models, "
                   "./models-smoke with --smoke)")
    p.add_argument("--work", type=Path, default=HERE / "microwakeword-work", help="working directory (large)")
    p.add_argument("--samples", type=int, default=20000, help="synthetic positive samples")
    p.add_argument("--steps", type=int, default=20000, help="training steps")
    p.add_argument("--cutoff", type=float, default=0.97, help="probability_cutoff written to the manifest")
    p.add_argument("--custom-samples", type=Path, default=RECORDINGS / "validated", help="your reviewed wake word clips")
    p.add_argument("--custom-negatives", type=Path, default=RECORDINGS / "negative", help="your false triggers")
    p.add_argument("--piper-python", type=Path, default=HERE / "pythonvenv" / "bin" / "python",
                   help="python with piper-sample-generator's dependencies (the openWakeWord venv)")
    p.add_argument("--retrain", action="store_true", help="train again although a trained model exists")
    p.add_argument("--smoke", action="store_true", help="a tiny run that checks the pipeline (minutes)")
    args = p.parse_args()

    if args.output is None:
        args.output = HERE / ("models-smoke" if args.smoke else "models")
    # Absolute before anything changes directory.
    for name in ("output", "work", "custom_samples", "custom_negatives"):
        setattr(args, name, getattr(args, name).resolve())
    args.piper_python = args.piper_python.absolute()  # a venv's python is a symlink: don't resolve it
    work = args.work
    if args.smoke:
        args.samples, args.steps = min(args.samples, 50), min(args.steps, 200)
        work = work.with_name(work.name + "-smoke")
    work.mkdir(parents=True, exist_ok=True)
    check_prerequisites(args)

    samples = stage_samples(work, args)
    aug = stage_augment(work, args)
    features = stage_features(work, samples, aug, args)
    features += stage_negatives(work, args)
    model = stage_train(work, features, args)
    stage_export(model, args)


if __name__ == "__main__":
    main()
