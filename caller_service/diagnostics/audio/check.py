"""Offline level and timing checks for a pair of synchronous MixMonitor WAVs."""

import argparse
from array import array
import json
import math
from pathlib import Path
from statistics import median
import sys
import wave

RATE = 8000
FRAME_MS = 20
FRAME = RATE * FRAME_MS // 1000
MIN_ACTIVE = 5
NAMES = ("received", "restaurant")
LABELS = {"received": "Помощник", "restaurant": "Ресторан", None: "—"}


def dbfs(amplitude):
    return round(20 * math.log10(amplitude / 32768), 2) if amplitude else None


def read_channel(source, threshold):
    """Read one frame at a time. Never retain or export the PCM stream."""
    with wave.open(str(source) if isinstance(source, Path) else source, "rb") as wav:
        if (wav.getframerate(), wav.getnchannels(), wav.getsampwidth(), wav.getcomptype()) != (
                RATE, 1, 2, "NONE"):
            raise ValueError("ожидается несжатый WAV PCM16 mono 8000 Гц")
        size = wav.getnframes()
        if not size:
            raise ValueError("пустая дорожка")
        cutoff = 32768 * 10 ** (threshold / 20)
        near = 32768 * 10 ** (-1 / 20)
        peak = rail = near_rail = active_samples = 0
        peak_at = None
        mask, levels = [], []
        for offset in range(0, size, FRAME):
            pcm = array("h", wav.readframes(FRAME))
            if len(pcm) != min(FRAME, size - offset):
                raise ValueError("запись обрывается до заявленного конца WAV")
            if sys.byteorder != "little":
                pcm.byteswap()
            frame_peak = max(abs(min(pcm)), max(pcm))
            if frame_peak > peak:
                peak = frame_peak
                peak_at = (offset + next(i for i, x in enumerate(pcm) if abs(x) == peak)) / RATE
            rail += pcm.count(-32768) + pcm.count(32767)
            near_rail += sum(abs(x) >= near for x in pcm)
            rms = math.sqrt(sum(x * x for x in pcm) / len(pcm))
            mask.append(rms >= cutoff)
            if mask[-1]:
                active_samples += len(pcm)
                levels.append(rms)
    return size, mask, {
        "peak_dbfs": dbfs(peak),
        "peak_at_s": peak_at,
        "rail_samples": rail,
        "near_rail_samples": near_rail,
        "active_s": active_samples / RATE,
        "median_active_rms_dbfs": dbfs(median(levels)) if levels else None,
    }


def intervals(mask, gap_ms):
    """Merge short pauses only within one channel. Drop isolated transients."""
    start = end = count = 0
    for i, active in enumerate(mask):
        if not active:
            continue
        if count and (i - end) * FRAME_MS > gap_ms:
            if count >= MIN_ACTIVE:
                yield start, end
            count = 0
        if not count:
            start = i
        end = i + 1
        count += 1
    if count >= MIN_ACTIVE:
        yield start, end


def analyze(received, restaurant, threshold=-40.0, gap_ms=600):
    if not -96 <= threshold < 0 or gap_ms < 0 or gap_ms % FRAME_MS:
        raise ValueError("порог от −96 до 0 dBFS (0 исключён), пауза кратна 20 мс и неотрицательна")
    n, left, a = read_channel(received, threshold)
    other, right, b = read_channel(restaurant, threshold)
    if n != other:
        raise ValueError("дорожки разной длины, синхронизацию нужно проверить вручную")

    def span(i, j):
        start, end = i * FRAME, min(j * FRAME, n)
        return {"start_s": start / RATE, "end_s": end / RATE, "duration_s": (end - start) / RATE}

    turns = []
    states = [0] * len(left)
    for channel, mask in enumerate((left, right)):
        for i, j in intervals(mask, gap_ms):
            turns.append({"channel": NAMES[channel], **span(i, j)})
            for k in range(i, j):
                states[k] |= 1 << channel
    turns.sort(key=lambda t: t["start_s"])

    # State 0 is silence, 1/2 denote a single channel, 3 marks an overlap.
    # This also handles a short interjection completely inside a longer turn.
    pauses, overlaps = [], []
    i = 0
    for j in range(1, len(states) + 1):
        if j < len(states) and states[j] == states[i]:
            continue
        if states[i] == 3:
            overlaps.append(span(i, j))
        elif states[i] == 0:
            previous = states[i - 1] if i else 0
            following = states[j] if j < len(states) else 0
            pauses.append({"before": NAMES[previous - 1] if previous in (1, 2) else None,
                           "after": NAMES[following - 1] if following in (1, 2) else None,
                           **span(i, j)})
        i = j
    simultaneous = sum(min(FRAME, n - k * FRAME) for k, (x, y) in enumerate(zip(left, right))
                       if x and y)
    return {
        "duration_s": n / RATE,
        "settings": {"threshold_dbfs": threshold, "frame_ms": FRAME_MS,
                     "gap_ms": gap_ms, "min_active_frames": MIN_ACTIVE},
        "channels": dict(zip(NAMES, (a, b))),
        "turns": turns, "pauses": pauses, "overlaps": overlaps,
        "simultaneous_active_s": simultaneous / RATE,
        "turn_overlap_s": sum(round(x["duration_s"] * RATE) for x in overlaps) / RATE,
    }


def report(data):
    def level(v):
        return "—" if v is None else f"{v:.2f} dBFS"

    print(f"Длительность {data['duration_s']:.3f} с. Границы реплик приблизительные.")
    for name, ch in data["channels"].items():
        at = f" на {ch['peak_at_s']:.3f} с" if ch["peak_at_s"] is not None else ""
        print(f"{LABELS[name]} ({name}). Активно {ch['active_s']:.3f} с, медиана RMS {level(ch['median_active_rms_dbfs'])}, "
              f"пик {level(ch['peak_dbfs'])}{at}, на пределе PCM {ch['rail_samples']}, "
              f"от −1 dBFS {ch['near_rail_samples']} отсч.")
    print(f"Одновременно выше порога {data['simultaneous_active_s']:.3f} с. "
          f"Пересечение реплик {data['turn_overlap_s']:.3f} с.")
    for group, rows in (("Реплики", data["turns"]), ("Паузы", data["pauses"]),
                        ("Пересечения", data["overlaps"])):
        print(f"\n{group} ({len(rows)})")
        for r in rows:
            note = ""
            if "channel" in r:
                note = LABELS[r["channel"]]
            elif "before" in r:
                note = f"{LABELS[r['before']]} → {LABELS[r['after']]}"
            print(f"  {r['start_s']:7.3f}–{r['end_s']:7.3f} с   {r['duration_s']:6.3f} с   {note}")


def main():
    parser = argparse.ArgumentParser(description="Сравнить синхронные WAV без распознавания речи")
    parser.add_argument("directory", type=Path, help="каталог с received.wav и restaurant.wav")
    parser.add_argument("--threshold", type=float, default=-40, help="порог RMS в dBFS")
    parser.add_argument("--gap-ms", type=int, default=600, help="пауза внутри реплики, мс")
    parser.add_argument("--json", action="store_true", help="вывести показатели в формате JSON")
    args = parser.parse_args()
    try:
        metrics = analyze(args.directory / "received.wav", args.directory / "restaurant.wav",
                          args.threshold, args.gap_ms)
    except (ValueError, OSError, wave.Error, EOFError) as exc:
        parser.error(str(exc) or "повреждён заголовок WAV")
    if args.json:
        print(json.dumps(metrics, ensure_ascii=False, allow_nan=False, indent=2))
    else:
        report(metrics)


if __name__ == "__main__":
    main()
