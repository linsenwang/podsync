#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""把 podsync 下载到本地的音频做响度归一化（服务端，播放端不再处理音频）。

用法：
  * post_episode_download 钩子：不传参数，读环境变量 EPISODE_FILE
      EPISODE_FILE 是相对 data_dir 的路径，如 "B1_XD/xxxx.mp3"
  * 存量回填（幂等，可反复跑）：
      python3 /app/patches/normalize-audio.py --all [--workers 2] [--dry-run]

做法：
  * MP3 优先用 mp3gain 直接改每帧 global_gain：无损、文件大小不变。
    只有静态增益能把响度带到目标附近时才用这一条。
  * 峰值把静态增益卡死（继续静音会差好几 LU）、或不是 MP3 时，用 ffmpeg
    loudnorm 重编码；能线性补偿就用 linear，否则用 dynamic 压缩动态范围。
  * 目标是 -14 LUFS / -1.5 dBTP，保留编码峰值余量。
  * 顺带压体积：L-R 比中置低 24 dB 以上的双单声道降到 64k mono，
    真实立体声降到 96k stereo；码率已经在目标 12% 以内的不再重编码。

文件是“临时文件写完再原子替换”，任何一步失败都保留原文件。已经是目标
响度的文件会直接跳过，所以 --all 中断后重跑不会反复重编码。
"""

from __future__ import annotations

import argparse
import json
import math
import os
import re
import shutil
import struct
import subprocess
import sys
import threading
import time
from concurrent.futures import ThreadPoolExecutor, as_completed
from pathlib import Path

DATA_DIR = Path(os.environ.get("PODSYNC_DATA_DIR", "/app/data"))
TARGET_I = -14.0          # integrated loudness, LUFS
TARGET_TP = -1.5          # true peak, dBTP
ENCODE_TP = -2.5          # 重编码再留 1 dB，抵消 MP3/AAC 编码后的 true peak 过冲
TARGET_LRA = 11.0         # loudness range
TOLERANCE_LU = 1.0        # 已经在这个范围内就不动（±1 LU 是播客通用的容差）
MIN_INPUT_I = -50.0       # 低于这个基本是静音/底噪，别把噪声放大 30 dB
MIN_SECONDS = 5.0         # 太短的片段 loudnorm 不稳，直接跳过
# 压缩目标：双单声道降到 64k mono，真实立体声降到 96k stereo。
# 码率已经在目标 12% 以内就不再动，避免把已经压过的文件再压一遍。
MONO_KBPS = 64
STEREO_KBPS = 96
BITRATE_SLACK = 1.12
MONO_SIDE_DB = -24.0      # L-R 比中置低 24 dB 以上，按双单声道处理
AUDIO_EXTS = {".mp3", ".m4a", ".mp4", ".aac", ".ogg", ".oga", ".opus", ".wav", ".flac"}
# loudnorm 第一遍打印的 JSON（多行）
_JSON_RE = re.compile(r"\{[^{}]*\"input_i\"[^{}]*\}", re.S)


def log(msg: str) -> None:
    print(f"[normalize] {msg}", flush=True)


def run(cmd: list[str]) -> subprocess.CompletedProcess:
    return subprocess.run(
        cmd,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        errors="replace",
    )


def run_raw(cmd: list[str]) -> subprocess.CompletedProcess:
    return subprocess.run(
        cmd,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )


def probe(path: Path) -> dict | None:
    """读取第一个音频流的采样率/声道/码率，以及容器时长。"""
    r = run([
        "ffprobe", "-v", "error", "-select_streams", "a:0",
        "-show_entries", "stream=codec_name,sample_rate,channels,bit_rate:format=duration,bit_rate,format_name",
        "-of", "json", str(path),
    ])
    if r.returncode != 0:
        return None
    try:
        data = json.loads(r.stdout or "{}")
        streams = data.get("streams") or []
        if not streams:
            return None
        s = streams[0]
        fmt = data.get("format") or {}
        return {
            "format": fmt.get("format_name"),
            "codec": (s.get("codec_name") or "").lower(),
            "sample_rate": int(s.get("sample_rate") or 0),
            "channels": int(s.get("channels") or 0),
            "bit_rate": int(s.get("bit_rate") or fmt.get("bit_rate") or 0),
            "duration": float(fmt.get("duration") or 0),
        }
    except (ValueError, TypeError):
        return None


def duration_matches(path: Path, info: dict, output_seconds: float) -> bool:
    if abs(output_seconds - info["duration"]) <= 2.0:
        return True
    if info["format"] != "mp3":
        return False
    # 缺少 Xing 头的 VBR MP3 可能只能按码率估算时长。逐包读取原始时间戳复核。
    r = run(["ffmpeg", "-v", "error", "-nostdin", "-i", str(path), "-map", "0:a:0",
             "-c", "copy", "-progress", "pipe:1", "-nostats", "-f", "null", "-"])
    times = re.findall(r"^out_time_us=(\d+)$", r.stdout, re.M)
    return bool(r.returncode == 0 and times and "progress=end" in r.stdout
                and abs(int(times[-1]) / 1e6 - output_seconds) <= 2.0)


def analyze(path: Path) -> dict | None:
    """loudnorm 第一遍：只分析，不写文件。"""
    r = run([
        "ffmpeg", "-hide_banner", "-nostdin", "-i", str(path),
        "-map", "0:a:0", "-af",
        f"loudnorm=I={TARGET_I}:TP={ENCODE_TP}:LRA={TARGET_LRA}:print_format=json",
        "-f", "null", "-",
    ])
    if r.returncode != 0:
        return None
    m = _JSON_RE.search(r.stderr or "")
    if not m:
        return None
    try:
        data = json.loads(m.group(0))
        return {
            "input_i": float(data["input_i"]),
            "input_tp": float(data["input_tp"]),
            "input_lra": float(data["input_lra"]),
            "input_thresh": float(data["input_thresh"]),
            "target_offset": float(data.get("target_offset") or 0),
        }
    except (KeyError, ValueError, TypeError):
        return None


def side_mid_db(path: Path, info: dict) -> float:
    """量中段 20 秒的 side/mid 能量比（dB）。越低越接近双单声道。"""
    dur = info["duration"]
    if not dur or info.get("channels", 0) < 2:
        return -999.0
    start = max(0.0, min(dur - MIN_SECONDS, dur / 2 - 10.0))
    span = min(20.0, max(MIN_SECONDS, dur - start))
    r = run_raw([
        "ffmpeg", "-v", "error", "-nostdin", "-ss", f"{start:.2f}", "-t", f"{span:.2f}",
        "-i", str(path), "-map", "0:a:0", "-f", "f32le", "-ar", "16000", "-ac", "2", "-",
    ])
    if r.returncode != 0 or not r.stdout:
        return -999.0
    n = len(r.stdout) // 8           # 每帧 2 个 float32
    if n < 1000:
        return -999.0
    vals = struct.unpack_from("<%df" % (n * 2), r.stdout, 0)
    side = mid = 0.0
    for i in range(0, n * 2, 2):
        l = vals[i]
        rr = vals[i + 1]
        s = l - rr
        m = (l + rr) * 0.5
        side += s * s
        mid += m * m
    if mid <= 1e-20:
        return -999.0
    return 10.0 * math.log10(max(1e-20, side) / mid)


def desired_bitrate(ext: str, mono: bool) -> int:
    if ext in (".wav", ".flac"):
        return 0
    if ext in (".ogg", ".oga", ".opus"):
        return 48 if mono else 64
    return MONO_KBPS if mono else STEREO_KBPS


def encoder_args(ext: str, kbps: int) -> list[str] | None:
    br = max(32, kbps)
    if ext == ".mp3":
        return ["-c:a", "libmp3lame", "-b:a", f"{br}k"]
    if ext in (".m4a", ".mp4", ".aac"):
        return ["-c:a", "aac", "-b:a", f"{br}k"]
    if ext in (".ogg", ".oga", ".opus"):
        # libopus 只支持 48k 系采样率，交给 ffmpeg 重采样
        return ["-c:a", "libopus", "-b:a", f"{br}k", "-ar", "48000"]
    if ext == ".wav":
        return ["-c:a", "pcm_s16le"]
    if ext == ".flac":
        return ["-c:a", "flac"]
    return None


def already_ok(a: dict) -> bool:
    return (abs(a["input_i"] - TARGET_I) <= TOLERANCE_LU
            and a["input_tp"] <= TARGET_TP + 0.5)


def gain_steps(gain_db: float) -> int:
    """mp3gain 的增益单位是 1.5 dB，四舍五入到最近的整数档。"""
    x = gain_db / 1.5
    steps = int(x + 0.5) if x >= 0 else int(x - 0.5)
    return max(-40, min(40, steps))


def normalize(path: Path, force: bool = False, dry_run: bool = False) -> str:
    """处理一个文件。返回 normalized / skip / dry / error。"""
    name = path.name
    ext = path.suffix.lower()
    if ext not in AUDIO_EXTS:
        return "skip"
    try:
        st = path.stat()
    except OSError as e:
        log(f"{name}: stat failed: {e}")
        return "error"
    info = probe(path)
    if not info or not info["duration"]:
        log(f"{name}: missing audio or duration")
        return "error"
    convert = ext == ".mp3" and (info["codec"] != "mp3" or info["format"] != "mp3")
    if st.st_size < 64 * 1024 or info["duration"] < MIN_SECONDS:
        return "skip"

    loud = analyze(path)
    if not loud:
        log(f"{name}: loudness analysis failed")
        return "error"
    if not math.isfinite(loud["input_i"]) or not math.isfinite(loud["input_tp"]):
        log(f"{name}: silent/empty audio, skip")
        return "skip"
    if loud["input_i"] < MIN_INPUT_I:
        log(f"{name}: {loud['input_i']:.1f} LUFS, essentially silent, skip")
        return "skip"
    src_kbps = int(round(info["bit_rate"] / 1000)) if info["bit_rate"] else 0
    mono = info["channels"] <= 1
    if info["channels"] > 1 and src_kbps > MONO_KBPS * BITRATE_SLACK:
        mono = side_mid_db(path, info) <= MONO_SIDE_DB
    desired = desired_bitrate(ext, mono)
    need_compress = bool(desired and src_kbps > desired * BITRATE_SLACK)

    if not convert and not force and already_ok(loud) and not need_compress:
        log(f"{name}: already {loud['input_i']:.1f} LUFS, {src_kbps or '?'}k "
            f"{'mono' if mono else 'stereo'}, skip")
        return "skip"

    target_gain = TARGET_I - loud["input_i"]
    # 静态增益不能把 true peak 推过 TARGET_TP；峰值把增益卡死时，
    # 继续做静态增益只能得到 -25 LUFS 这种半成品，改走动态重编码。
    headroom = TARGET_TP - loud["input_tp"]
    dynamic = target_gain > headroom + TOLERANCE_LU

    # MP3 优先走 mp3gain：直接改每帧的 global_gain，无损、文件大小不变，
    # 也比解码重编码快得多（现有本地音频全是 mp3）。只有不需要压缩、
    # 且静态增益能把响度带到目标 ±1 LU 以内时才用它。
    if not convert and ext == ".mp3" and shutil.which("mp3gain") and not need_compress:
        steps = min(gain_steps(target_gain), math.floor(headroom / 1.5))
        actual_i = loud["input_i"] + steps * 1.5
        if steps == 0 and abs(loud["input_i"] - TARGET_I) <= TOLERANCE_LU:
            log(f"{name}: already {loud['input_i']:.1f} LUFS, {src_kbps}k "
                f"{'mono' if mono else 'stereo'}, skip")
            return "skip"
        if steps != 0 and abs(actual_i - TARGET_I) <= TOLERANCE_LU:
            if dry_run:
                log(f"{name}: would apply {steps * 1.5:+.1f} dB (lossless) "
                    f"{loud['input_i']:.1f} -> {actual_i:.1f} LUFS")
                return "dry"
            if shutil.disk_usage(path.parent).free < st.st_size + 16 * 1024 * 1024:
                log(f"{name}: not enough free disk space, skip")
                return "error"
            tmp = path.with_name(f".{path.stem}.gain-{os.getpid()}-{threading.get_ident()}{path.suffix}")
            ok = False
            try:
                shutil.copy2(path, tmp)
                r = run(["mp3gain", "-g", str(steps), "-c", "-s", "s", "-p", "-q", str(tmp)])
                if r.returncode != 0:
                    tail = (r.stderr or r.stdout or "").strip().splitlines()[-3:]
                    log(f"{name}: mp3gain failed: {' | '.join(tail)}")
                    return "error"
                out = probe(tmp)
                if not out or not out["duration"] or abs(out["duration"] - info["duration"]) > 1.0:
                    log(f"{name}: gain-adjusted file is invalid, keep original")
                    return "error"
                os.replace(tmp, path)
                ok = True
                try:
                    os.utime(path, ns=(st.st_atime_ns, st.st_mtime_ns))
                except OSError:
                    pass
                log(f"{name}: {loud['input_i']:.1f} -> {actual_i:.1f} LUFS "
                    f"(lossless {steps * 1.5:+.1f} dB)")
                return "normalized"
            finally:
                if not ok:
                    try:
                        tmp.unlink()
                    except OSError:
                        pass

    if desired:
        out_kbps = desired if need_compress or convert else min(src_kbps or desired, desired)
    else:
        out_kbps = src_kbps or 0
    mode = f"{'mono' if mono else 'stereo'}" + (f" {out_kbps}k" if out_kbps else "")

    if dry_run:
        log(f"{name}: would normalize {loud['input_i']:.1f} -> {TARGET_I:.1f} LUFS "
            f"({'dynamic' if dynamic else 'linear'} re-encode, {mode})")
        return "dry"

    enc = encoder_args(ext, out_kbps)
    if not enc:
        log(f"{name}: unsupported container {ext}, skip")
        return "skip"

    need = st.st_size + 32 * 1024 * 1024
    if shutil.disk_usage(path.parent).free < need:
        log(f"{name}: not enough free disk space, skip")
        return "error"

    tmp = path.with_name(f".{path.stem}.norm-{os.getpid()}-{threading.get_ident()}{path.suffix}")
    af = (
        f"loudnorm=I={TARGET_I}:TP={ENCODE_TP}:LRA={TARGET_LRA}:"
        f"measured_I={loud['input_i']}:measured_LRA={loud['input_lra']}:"
        f"measured_TP={loud['input_tp']}:measured_thresh={loud['input_thresh']}:"
        f"offset={loud['target_offset']}:print_format=none"
    )
    if not dynamic:
        af += ":linear=true"
        # 线性增益时编码器仍可能在峰值上冒一点，编码前限幅留余量；
        # dynamic 模式 loudnorm 自带限幅，再加一层会把整体响度压到 -18。
        af += f",alimiter=level_in=1:level_out=1:limit={10 ** (ENCODE_TP / 20):.6f}:attack=5:release=50:level=false"
    cmd = [
        "ffmpeg", "-hide_banner", "-nostdin", "-y", "-i", str(path),
        "-map", "0:a:0", "-map_metadata", "0",
        "-af", af,
    ] + enc
    if ext not in (".ogg", ".oga", ".opus") and info["sample_rate"]:
        # loudnorm 内部会升到 192k，wav/flac 不指定 -ar 会把输出也留在 192k
        cmd += ["-ar", str(info["sample_rate"])]
    ch = 1 if mono else min(info["channels"] or 2, 2)
    cmd += ["-ac", str(ch)]
    cmd += [str(tmp)]

    ok = False
    try:
        r = run(cmd)
        if r.returncode != 0:
            tail = (r.stderr or "").strip().splitlines()[-3:]
            log(f"{name}: ffmpeg failed: {' | '.join(tail)}")
            return "error"
        out = probe(tmp)
        if not out or not out["duration"]:
            log(f"{name}: encoded file has no audio stream")
            return "error"
        if not duration_matches(path, info, out["duration"]):
            log(f"{name}: duration changed {info['duration']:.1f}->{out['duration']:.1f}s, keep original")
            return "error"
        os.replace(tmp, path)
        ok = True
        try:
            os.utime(path, ns=(st.st_atime_ns, st.st_mtime_ns))
        except OSError:
            pass
        log(f"{name}: {loud['input_i']:.1f} -> {TARGET_I:.1f} LUFS "
            f"({'dynamic' if dynamic else 'linear'} re-encode, {mode})")
        return "normalized"
    finally:
        if not ok:
            try:
                tmp.unlink()
            except OSError:
                pass


def hook_mode() -> int:
    raw = (os.environ.get("EPISODE_FILE") or "").strip()
    if not raw:
        log("EPISODE_FILE is not set")
        return 2
    path = Path(raw)
    if not path.is_absolute():
        path = DATA_DIR / path
    if not path.is_file():
        log(f"{path}: not found")
        return 1
    status = normalize(path)
    if status == "skip" and path.suffix.lower() == ".mp3":
        # Very short or silent inputs still need a real MP3 container.
        info = probe(path)
        if not info:
            return 1
        if info["codec"] != "mp3" or info["format"] != "mp3":
            tmp = path.with_name(f".{path.stem}.convert-{os.getpid()}.mp3")
            try:
                r = run(["ffmpeg", "-nostdin", "-v", "error", "-y", "-i", str(path),
                         "-map", "0:a:0", "-c:a", "libmp3lame", "-b:a", "96k", str(tmp)])
                out = probe(tmp) if r.returncode == 0 else None
                if not out or not out["duration"] or abs(out["duration"] - info["duration"]) > 2:
                    return 1
                os.replace(tmp, path)
            finally:
                tmp.unlink(missing_ok=True)
    return 0 if status in ("normalized", "skip") else 1


def iter_audio(min_age: float):
    """按 mtime 从新到旧列出待处理文件；跳过正在写入的新文件和隐藏临时文件。"""
    now = time.time()
    files = []
    for root, dirs, names in os.walk(DATA_DIR):
        dirs[:] = [d for d in dirs if not d.startswith(".")]
        for name in names:
            if name.startswith("."):
                continue
            p = Path(root) / name
            if p.suffix.lower() not in AUDIO_EXTS:
                continue
            try:
                st = p.stat()
            except OSError:
                continue
            if min_age and now - st.st_mtime < min_age:
                continue
            files.append((st.st_mtime, p))
    files.sort(key=lambda x: x[0], reverse=True)
    return [p for _, p in files]


def backfill(args) -> int:
    try:
        os.nice(10)
    except (AttributeError, OSError):
        pass
    files = iter_audio(args.min_age)
    if args.limit:
        files = files[:args.limit]
    if not files:
        log("no audio files to process")
        return 0
    log(f"{len(files)} file(s), workers={args.workers}, dry_run={args.dry_run}")

    counts = {"normalized": 0, "skip": 0, "dry": 0, "error": 0}
    started = time.time()
    with ThreadPoolExecutor(max_workers=max(1, args.workers)) as pool:
        futures = {
            pool.submit(normalize, p, args.force, args.dry_run): p
            for p in files
        }
        for i, fut in enumerate(as_completed(futures), 1):
            try:
                status = fut.result()
            except Exception as e:  # noqa: BLE001 - 单个文件失败不影响整体
                log(f"{futures[fut]}: unexpected error: {e}")
                status = "error"
            counts[status] = counts.get(status, 0) + 1
            if i % 25 == 0 or i == len(files):
                log(f"progress {i}/{len(files)} "
                    f"(normalized {counts['normalized']}, skipped {counts['skip']}, "
                    f"errors {counts['error']})")

    elapsed = time.time() - started
    log(f"done in {elapsed:.0f}s: normalized {counts['normalized']}, "
        f"skipped {counts['skip']}, would-normalize {counts['dry']}, errors {counts['error']}")
    return 0 if counts["error"] == 0 else 1


def main() -> int:
    ap = argparse.ArgumentParser(description="podsync 音频响度归一化")
    ap.add_argument("--all", action="store_true", help="遍历 data_dir 做存量回填")
    ap.add_argument("--workers", type=int, default=1, help="回填并发数（默认 1）")
    ap.add_argument("--dry-run", action="store_true", help="只分析，不写文件")
    ap.add_argument("--force", action="store_true", help="即使已经接近目标响度也重新编码")
    ap.add_argument("--limit", type=int, default=0, help="最多处理多少个文件")
    ap.add_argument("--min-age", type=float, default=300,
                    help="回填时跳过最近 N 秒内修改过的文件（默认 300）")
    args = ap.parse_args()
    if args.all:
        return backfill(args)
    return hook_mode()


if __name__ == "__main__":
    sys.exit(main())
