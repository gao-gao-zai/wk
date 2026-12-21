import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

from calibrate_live import parse_usage, window_samples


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
            rates = json.loads(target.read_text())["points_per_1k"]
            for value, expected in zip(rates, (2, 1, 4)):
                self.assertAlmostEqual(value, expected, places=4)
            result = subprocess.run([sys.executable, tools/"cost_multiplier.py", "--calibration", target,
                "--yuan", "1", "--credits", "1000", "--official", "4", "2", "8"], check=True, capture_output=True)
            self.assertIn("0.5×", result.stdout.decode())


if __name__ == "__main__":
    unittest.main()
