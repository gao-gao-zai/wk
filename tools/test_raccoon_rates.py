import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

from calibrate_live import parse_usage, window_samples
from cost_multiplier import RATE_NAMES


class RaccoonCalibration(unittest.TestCase):
    def test_missing_is_not_zero(self):
        usage = dict(prompt_tokens=100, completion_tokens=2, prompt_tokens_details=dict(cached_tokens=40))
        for value in (None, False, -1, float("nan")):
            with self.assertRaises(ValueError):
                parse_usage(dict(usage, credit=value), True)
        self.assertEqual(parse_usage(dict(usage, creditsConsumed=2.5), True)["credit"], 2.5)
        with self.assertRaises(ValueError):
            parse_usage(dict(usage, credit=1, prompt_cache_miss_tokens=12), True)
        result = parse_usage(dict(usage, credit=0), True)
        self.assertEqual((result["miss"], result["hit"], result["credit"]), (60, 40, 0))
        with self.assertRaises(ValueError):
            parse_usage(dict(prompt_tokens=2, completion_tokens=3, credit=1), True)

    def test_exclusive_windows_and_multiplier(self):
        doc = {"model": "raccoon/test", "account_id": "synthetic", "windows": []}
        for miss, hit, out in [(1, 0, 1), (2, 1, 1), (1, 2, 3), (3, 1, 2), (1, 3, 2)]:
            doc["windows"].append(dict(input_tokens=(miss+hit)*1000, cache_read_tokens=hit*1000,
                output_tokens=out*1000, before=100, after=100-(miss*2+hit+out*4), exclusive=True, settled=True))
        doc["windows"][0]["exclusive"] = False
        with self.assertRaises(ValueError):
            window_samples(doc, doc["model"])
        doc["windows"][0]["exclusive"] = True
        with tempfile.TemporaryDirectory() as folder:
            source = Path(folder)/"windows.json"
            target = Path(folder)/"rates.json"
            source.write_text(json.dumps(doc))
            tools = Path(__file__).parent
            subprocess.run([sys.executable, tools/"calibrate_live.py", "--model", doc["model"],
                "--precision", "0.000001", "--windows", source, "--json", target], check=True, capture_output=True)
            data = json.loads(target.read_text())
            self.assertTrue(data["pricing_ready"])
            rates = data["points_per_1k"]
            for value, expected in zip(rates, (2, 1, 4)):
                self.assertAlmostEqual(value, expected, places=4)
            result = subprocess.run([sys.executable, tools/"cost_multiplier.py", "--calibration", target,
                "--yuan", "1", "--credits", "1000", "--official", "4", "2", "8"], check=True, capture_output=True)
            self.assertIn("0.5×", result.stdout.decode())
            self.assertIn("倍率区间", result.stdout.decode())

    def test_full_rank_windows_can_still_be_ambiguous(self):
        doc = {"model": "raccoon/test", "account_id": "synthetic", "windows": []}
        for miss, hit, out, cost in [(1, 0, 1, 6), (1, 1, 1, 9), (1, 0, 2, 9), (2, 1, 1, 12)]:
            doc["windows"].append(dict(input_tokens=(miss+hit)*1000, cache_read_tokens=hit*1000,
                output_tokens=out*1000, before=100, after=100-cost, exclusive=True, settled=True))
        with tempfile.TemporaryDirectory() as folder:
            source, target = Path(folder)/"windows.json", Path(folder)/"rates.json"
            source.write_text(json.dumps(doc))
            tools = Path(__file__).parent
            fit = subprocess.run([sys.executable, tools/"calibrate_live.py", "--model", doc["model"],
                "--precision", "1", "--windows", source, "--json", target], capture_output=True)
            self.assertEqual(fit.returncode, 2)
            data = json.loads(target.read_text())
            self.assertFalse(data["pricing_ready"])
            self.assertAlmostEqual(data["total_violation"], 0)
            self.assertEqual(data["intervals"][RATE_NAMES[1]], {"lo": 1, "hi": 5})
            # Legacy files have no readiness flag. Recheck by name, even in a different order.
            del data["pricing_ready"]
            data["intervals"] = dict(reversed(data["intervals"].items()))
            target.write_text(json.dumps(data))
            result = self.run_cost(target)
            self.assertIn("[0.5×, 2.5×]", result.stdout.decode())
            self.assertNotIn("点估计", result.stdout.decode())

    def run_cost(self, target):
        result = subprocess.run([sys.executable, Path(__file__).parent/"cost_multiplier.py",
            "--calibration", target, "--yuan", "1", "--credits", "1000", "--official", "4", "2", "8"],
            capture_output=True)
        self.assertEqual(result.returncode, 2)
        self.assertIn("不可可靠定价", result.stderr.decode())
        return result

    def test_invalid_or_unreliable_calibration(self):
        with tempfile.TemporaryDirectory() as folder:
            target = Path(folder)/"rates.json"
            normal = {k: {"lo": 0.9, "hi": 1.1} for k in RATE_NAMES}
            for interval, violation in [(None, 0), (normal, 0.01), (normal, None), (normal, -1)] + [
                ({**normal, RATE_NAMES[0]: {"lo": lo, "hi": hi}}, 0)
                for lo, hi in [(0, 1), (1, 2), (2, 1), (2, 3), (-1, 1), (1, float("inf")), (False, 1)]]:
                with self.subTest(interval=interval, violation=violation):
                    target.write_text(json.dumps(dict(model="raccoon/test", points_per_1k=[1, 1, 1],
                        intervals=interval, total_violation=violation, pricing_ready=True)))
                    self.run_cost(target)


if __name__ == "__main__":
    unittest.main()
