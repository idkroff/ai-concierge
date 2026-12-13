"""Generate short PCM fixtures in memory. No real call files are required."""

import io
import json
import struct
import unittest
import wave

from check import FRAME, RATE, analyze


def wav(samples, rate=RATE, channels=1):
    stream = io.BytesIO()
    with wave.open(stream, "wb") as file:
        file.setnchannels(channels)
        file.setsampwidth(2)
        file.setframerate(rate)
        file.writeframes(struct.pack(f"<{len(samples)}h", *samples))
    stream.seek(0)
    return stream


def frames(*segments):
    return wav([value for count, value in segments for _ in range(count * FRAME)])


class AudioTests(unittest.TestCase):
    def test_silence(self):
        data = analyze(frames((10, 0)), frames((10, 0)))
        self.assertEqual(data["duration_s"], 0.2)
        self.assertEqual(data["turns"], [])
        self.assertEqual(data["pauses"][0]["duration_s"], 0.2)
        self.assertIsNone(data["channels"]["received"]["peak_dbfs"])
        self.assertIsNone(data["channels"]["received"]["median_active_rms_dbfs"])
        json.dumps(data, allow_nan=False)

    def test_levels_and_limits(self):
        samples = [16384] * (5 * FRAME) + [32767, -32768, 31000, 0]
        ch = analyze(wav(samples), wav([0] * len(samples)))["channels"]["received"]
        self.assertEqual(ch["peak_dbfs"], 0)
        self.assertEqual(ch["peak_at_s"], (5 * FRAME + 1) / RATE)
        self.assertEqual(ch["median_active_rms_dbfs"], -6.02)
        self.assertEqual(ch["rail_samples"], 2)
        self.assertEqual(ch["near_rail_samples"], 3)
        self.assertEqual(ch["active_s"], len(samples) / RATE)

    def test_partial_last_frame_is_not_padded(self):
        n = 5 * FRAME + 25
        data = analyze(wav([9000] * n), wav([9000] * n))
        self.assertEqual(data["turns"][1]["end_s"], n / RATE)
        self.assertEqual(data["simultaneous_active_s"], n / RATE)
        self.assertEqual(data["turn_overlap_s"], n / RATE)

    def test_short_impulse_not_a_turn(self):
        data = analyze(frames((4, 8000), (12, 0)), frames((16, 0)))
        self.assertFalse(data["turns"])
        self.assertEqual(data["channels"]["received"]["active_s"], 0.08)

    def test_gap_at_boundary_and_reply(self):
        data = analyze(frames((5, 8000), (2, 0), (5, 8000), (10, 0)),
                       frames((17, 0), (5, 8000)), gap_ms=40)
        self.assertEqual(len(data["turns"]), 2)
        self.assertEqual(data["turns"][0]["end_s"], 0.24)
        self.assertEqual(data["pauses"], [{"before": "received", "after": "restaurant",
                                           "start_s": 0.24, "end_s": 0.34, "duration_s": 0.1}])

    def test_nested_turn_not_mistaken_for_simultaneous_sound(self):
        data = analyze(frames((5, 8000), (5, 0), (5, 8000)),
                       frames((5, 0), (5, 8000), (5, 0)))
        self.assertEqual(data["turn_overlap_s"], 0.1)
        self.assertEqual(data["simultaneous_active_s"], 0)
        self.assertEqual(data["pauses"], [])

    def test_overlap_with_sound(self):
        data = analyze(frames((8, 8000), (4, 0)), frames((6, 0), (6, 8000)))
        self.assertEqual(data["overlaps"], [{"start_s": 0.12, "end_s": 0.16, "duration_s": 0.04}])
        self.assertEqual(data["simultaneous_active_s"], 0.04)

    def test_reject_incompatible_inputs(self):
        for invalid in (wav([]), wav([1] * 8, rate=16000), wav([1] * 16, channels=2),
                        wav([1] * 9), io.BytesIO(wav([1] * 8).getvalue()[:-2])):
            with self.assertRaises(ValueError):
                analyze(invalid, wav([0] * 8))
        for params in ({"gap_ms": -20}, {"gap_ms": 15}, {"threshold": float("nan")}):
            with self.assertRaises(ValueError):
                analyze(None, None, **params)


if __name__ == "__main__":
    unittest.main()
