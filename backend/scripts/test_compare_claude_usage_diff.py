import io
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path

from compare_claude_usage_diff import PATHS, compare_distribution, creation_cost, has_cache_bucket_regression, has_new_duplicate_input


class DuplicateInputTests(unittest.TestCase):
    def test_counts_input_above_reported_miss_while_cache_is_billed(self):
        baseline = (40, 7, 60, 0, 0, 0)
        candidate = (100, 7, 60, 0, 0, 0)
        frames = (
            '{"input_tokens":100} || '
            '{"input_tokens":40,"prompt_cache_miss_tokens":40,"prompt_cache_hit_tokens":60}'
        )

        self.assertTrue(has_new_duplicate_input(baseline, candidate, frames))

    def test_counts_new_duplicate_inclusive_prompt_without_miss(self):
        baseline = (50, 7, 30, 20, 20, 0)
        frames = '{"input_tokens":100,"prompt_tokens":100,"cache_read_input_tokens":30,"cache_creation_input_tokens":20}'
        self.assertTrue(has_new_duplicate_input(baseline, (100, 7, 30, 20, 20, 0), frames))
        self.assertFalse(has_new_duplicate_input(baseline, baseline, frames))
        frames = frames.replace('"input_tokens":100', '"input_tokens":75')
        self.assertFalse(has_new_duplicate_input(baseline, (75, 7, 30, 20, 20, 0), frames))

    def test_does_not_flag_input_increase_without_reported_miss(self):
        baseline = (40, 7, 60, 0, 0, 0)
        candidate = (100, 7, 60, 0, 0, 0)
        frames = '{"input_tokens":100} || {"input_tokens":100,"cache_read_input_tokens":60}'

        self.assertFalse(has_new_duplicate_input(baseline, candidate, frames))

    def test_zero_miss_allows_input_required_by_later_prompt(self):
        baseline = (0, 40, 0, 50, 8, 12)
        candidate = (5, 40, 45, 50, 8, 12)
        frames = (
            '{"input_tokens":100,"prompt_cache_miss_tokens":0} || '
            '{"cached_tokens":45,"prompt_tokens":100,"cache_creation_input_tokens":50}'
        )

        self.assertFalse(has_new_duplicate_input(baseline, candidate, frames))

    def test_explicit_zero_miss_detects_rebilling_cached_input(self):
        frames = '{"input_tokens":100,"prompt_cache_miss_tokens":0,"cache_read_input_tokens":100}'
        old = (0, 0, 100, 0, 0, 0)
        self.assertTrue(has_new_duplicate_input(old, (100, 0, 100, 0, 0, 0), frames))
        self.assertFalse(has_new_duplicate_input(old, old, frames))

    def test_does_not_flag_when_reported_miss_covers_candidate_input(self):
        baseline = (20, 7, 60, 0, 0, 0)
        candidate = (40, 7, 60, 0, 0, 0)
        frames = '{"prompt_cache_miss_tokens":40,"prompt_cache_hit_tokens":60}'

        self.assertFalse(has_new_duplicate_input(baseline, candidate, frames))

    def test_does_not_flag_when_later_input_snapshot_supersedes_miss(self):
        baseline = (40, 7, 60, 0, 0, 0)
        candidate = (70, 7, 60, 0, 0, 0)
        frames = (
            '{"input_tokens":100} || '
            '{"input_tokens":40,"prompt_cache_miss_tokens":40,"prompt_cache_hit_tokens":60} || '
            '{"input_tokens":70}'
        )

        self.assertFalse(has_new_duplicate_input(baseline, candidate, frames))

    def test_does_not_flag_when_later_prompt_total_explains_input(self):
        baseline = (70, 1, 30, 20, 0, 20)
        candidate = (100, 1, 30, 20, 0, 20)
        frames = (
            '{"input_tokens":70,"prompt_cache_miss_tokens":70} || '
            '{"input_tokens":70,"prompt_cache_miss_tokens":20,"prompt_tokens":150,'
            '"cache_read_input_tokens":30,"cache_creation_input_tokens":20}'
        )

        self.assertFalse(has_new_duplicate_input(baseline, candidate, frames))

    def test_requires_candidate_to_preserve_baseline_cache_buckets(self):
        baseline = (40, 7, 60, 10, 0, 10)
        candidate = (100, 7, 60, 9, 0, 9)
        frames = '{"prompt_cache_miss_tokens":40,"cache_read_input_tokens":60}'

        self.assertFalse(has_new_duplicate_input(baseline, candidate, frames))

    def test_does_not_flag_without_reported_cache(self):
        baseline = (40, 7, 0, 0, 0, 0)
        candidate = (100, 7, 0, 0, 0, 0)
        frames = '{"prompt_cache_miss_tokens":40}'

        self.assertFalse(has_new_duplicate_input(baseline, candidate, frames))

    def test_does_not_flag_when_cache_does_not_cover_candidate_deduction(self):
        baseline = (50, 1, 50, 20, 0, 20)
        candidate = (130, 1, 50, 20, 0, 20)
        frames = '{"input_tokens":130,"prompt_cache_miss_tokens":50,"cache_read_input_tokens":50}'

        self.assertFalse(has_new_duplicate_input(baseline, candidate, frames))

    def test_does_not_count_when_input_did_not_increase(self):
        usage = (40, 7, 60, 0, 0, 0)
        frames = '{"prompt_cache_miss_tokens":20,"prompt_cache_hit_tokens":60}'

        self.assertFalse(has_new_duplicate_input(usage, usage, frames))


class CacheBucketTests(unittest.TestCase):
    def test_accepts_shift_from_short_to_more_expensive_long_ttl(self):
        baseline = (50, 5, 10, 20, 10, 10)
        candidate = (50, 5, 10, 20, 4, 16)

        self.assertFalse(has_cache_bucket_regression(baseline, candidate))

    def test_four_ttl_costs_at_corpus_rates(self):
        self.assertEqual(25 + 40 + 25 + 50, creation_cost((0, 0, 0, 4, 1, 1, 1, 1)))
        before = (0, 0, 0, 20, 0, 10, 10, 0)
        self.assertFalse(has_cache_bucket_regression(before, (0, 0, 0, 20, 0, 0, 10, 10)))
        self.assertTrue(has_cache_bucket_regression(before, (0, 0, 0, 20, 0, 0, 20, 0)))

    def test_rejects_dilution_of_long_ttl(self):
        self.assertTrue(has_cache_bucket_regression((0, 0, 0, 20, 0, 20), (0, 0, 0, 20, 10, 10)))

    def test_accepts_cache_buckets_at_or_above_the_baseline_build(self):
        baseline = (50, 5, 10, 20, 10, 10)
        candidate = (50, 5, 12, 24, 12, 12)

        self.assertFalse(has_cache_bucket_regression(baseline, candidate))


class DifferentialClassificationTests(unittest.TestCase):
    def compare(self, frames, baseline, candidate, path="A", valid=True):
        def row(tokens):
            fields = ["1", frames]
            for label in PATHS:
                fields.append(label)
                fields.extend(map(str, tokens if label == path else (0,) * len(tokens)))
            return "\t".join(fields) + "\n"

        with tempfile.TemporaryDirectory() as tmp:
            old, new = Path(tmp) / "old", Path(tmp) / "new"
            old.write_text(row(baseline))
            new.write_text(row(candidate))
            output = io.StringIO()
            with redirect_stdout(output):
                passed = compare_distribution("fixture", str(old), str(new), 1)
        self.assertEqual(valid, passed, output.getvalue())
        line = next(line for line in output.getvalue().splitlines() if line.startswith(f"  {path}:"))
        return {k: int(v) for k, v in (term.split("=") for term in line.split()[1:])}

    def test_accounted_deduction_requires_visible_prompt_or_miss(self):
        old, new = (100, 5, 45, 0, 0, 0), (60, 5, 45, 0, 0, 0)
        for frame in ('{"prompt_tokens":100}', '{"prompt_cache_miss_tokens":60}'):
            self.assertEqual(1, self.compare(frame, old, new)["explained_input_reduction"])
        frames = '{"prompt_tokens":100} || {"input_tokens":60,"prompt_cache_hit_tokens":45}'
        self.assertEqual(1, self.compare(frames, old, new, path="D", valid=False)["unexplained"])
        self.assertEqual(1, self.compare('{"prompt_tokens":0}', old, new, valid=False)["unexplained"])

    def test_accounted_deduction_requires_formula_floor(self):
        old = (100, 5, 45, 0, 0, 0)
        self.assertEqual(1, self.compare('{"prompt_tokens":120}', old, (75, 5, 45, 0, 0, 0))["explained_input_reduction"])
        self.assertEqual(1, self.compare('{"prompt_tokens":120}', old, (60, 5, 45, 0, 0, 0), valid=False)["unexplained"])

    def test_accounted_deduction_preserves_reported_uncached_input(self):
        old = (100, 5, 30, 0, 0, 0)
        frames = '{"prompt_tokens":100,"input_tokens":75,"cache_read_input_tokens":30}'
        self.assertEqual(1, self.compare(frames, old, (75, 5, 30, 0, 0, 0))["explained_input_reduction"])
        self.assertEqual(1, self.compare(frames, old, (70, 5, 30, 0, 0, 0), valid=False)["unexplained"])

    def test_late_total_identifies_only_the_matching_native_counter(self):
        prefix = '{"input_tokens":100} || {"input_tokens":80} || '
        old = (40, 0, 70, 0, 0, 0)
        for suffix in ('{"prompt_tokens":100,"cache_read_input_tokens":70} || {"prompt_cache_miss_tokens":40}',
                       '{"prompt_tokens":100,"cache_read_input_tokens":70,"prompt_cache_miss_tokens":40}',
                       '{"prompt_cache_miss_tokens":40} || {"prompt_tokens":100,"cache_read_input_tokens":70}'):
            with self.subTest(suffix=suffix):
                frames = prefix + suffix
                self.assertEqual(0, self.compare(frames, old, (80, 0, 70, 0, 0, 0))["a_duplicate"])
                self.assertEqual(1, self.compare(frames, old, (100, 0, 70, 0, 0, 0), valid=False)["a_duplicate"])

    def test_explains_gap_above_miss_by_prompt_floor(self):
        frames = '{"prompt_tokens":100,"prompt_cache_miss_tokens":40,"cache_creation_input_tokens":50}'
        old, new = (40, 0, 0, 50, 50, 0), (50, 0, 0, 50, 50, 0)
        self.assertEqual(0, self.compare(frames, old, new)["a_duplicate"])
        self.assertEqual(1, self.compare(frames, old, (80, 0, 0, 50, 50, 0), valid=False)["a_duplicate"])

    def test_creation_overcount_uses_largest_visible_frame(self):
        frames = ('{"cache_creation_input_tokens":10,"cache_creation":{"ephemeral_1h_input_tokens":20}} || '
                  '{"cache_creation":{"ephemeral_5m_input_tokens":8,"ephemeral_1h_input_tokens":7}}')
        old = (0, 0, 0, 15, 8, 7)
        exact = (0, 0, 0, 20, 0, 20)
        self.assertEqual(0, self.compare(frames, old, exact)["new_overcount"])
        # A correct aggregate cannot legitimize an allocation that bills it twice.
        self.assertEqual(1, self.compare(frames, old, (0, 0, 0, 20, 20, 20), valid=False)["new_overcount"])
        self.assertEqual(1, self.compare(frames, old, (0, 0, 0, 21, 1, 20), valid=False)["new_overcount"])
        self.assertEqual(1, self.compare(frames, old, exact, path="E", valid=False)["new_overcount"])

    def test_only_proven_baseline_overcount_explains_a_cache_cost_drop(self):
        frames = ('{"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":20}} || '
                  '{"cache_creation":{"ephemeral_5m_input_tokens":20}}')
        old = (0, 0, 0, 40, 20, 20)
        counts = self.compare(frames, old, (0, 0, 0, 20, 0, 20))
        self.assertEqual(1, counts["baseline_overcount_fixed"])
        counts = self.compare(frames, old, (0, 0, 0, 20, 20, 0), valid=False)
        self.assertEqual(1, counts["unexplained"])

    def test_sparse_ttl_frames_have_independent_maxima(self):
        frames = ('{"cache_creation_input_tokens":null,"cache_creation":{"ephemeral_5m_input_tokens":20}} || '
                  '{"cache_creation":{"ephemeral_1h_input_tokens":30}}')
        old, new = (0, 0, 0, 20, 20, 0), (0, 0, 0, 50, 20, 30)
        self.assertEqual(0, self.compare(frames, old, new)["new_overcount"])
        self.assertEqual(1, self.compare(frames, old, (0, 0, 0, 51, 21, 30), valid=False)["new_overcount"])
        complete = frames.replace('null', '0')
        self.assertEqual(1, self.compare(complete, old, new, valid=False)["new_overcount"])

    def test_complete_frame_with_zero_detail_caps_all_four_ttls(self):
        frames = ('{"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":10}} || '
                  '{"cache_creation":{"ephemeral_12h_input_tokens":50,"ephemeral_30m_input_tokens":10}}')
        old = (0, 0, 0, 10, 0, 10, 0, 0)
        self.assertEqual(0, self.compare(frames, old, (0, 0, 0, 60, 0, 10, 0, 50))["new_overcount"])
        self.assertEqual(1, self.compare(frames, old, (0, 0, 0, 70, 0, 10, 10, 50), valid=False)["new_overcount"])

    def test_repartition_counts_rows_and_signed_cost(self):
        old, new = (90, 1, 10, 0, 0, 0), (70, 1, 30, 0, 0, 0)
        frames = '{"prompt_tokens":100,"cached_tokens":30} || {"cached_tokens":10}'
        counts = self.compare(frames, old, new)
        self.assertEqual((1, -360), (counts["cache_read_repartition"], counts["cache_read_repartition_cost_delta"]))
        self.assertEqual(0, self.compare(frames, new, new)["cache_read_repartition"])
        counts = self.compare(frames, old, (70, 5, 30, 0, 0, 0))
        self.assertEqual(-360, counts["cache_read_repartition_cost_delta"])
        self.assertEqual(40, counts["cache_read_repartition_row_cost_delta"])
        frames = '{"prompt_tokens":100,"input_tokens":80,"cached_tokens":30} || {"cached_tokens":10}'
        counts = self.compare(frames, old, (80, 1, 30, 0, 0, 0))
        self.assertEqual((1, -160), (counts["cache_read_repartition"], counts["cache_read_repartition_cost_delta"]))

    def test_read_repartition_separates_simultaneous_creation_change(self):
        frames = ('{"prompt_tokens":100,"cached_tokens":30} || '
                  '{"cached_tokens":10,"cache_creation_input_tokens":20}')
        old, new = (90, 0, 10, 0, 0, 0), (50, 0, 30, 20, 20, 0)
        counts = self.compare(frames, old, new)
        self.assertEqual(1, counts["cache_read_repartition"])
        self.assertEqual(1, counts["cache_read_repartition_with_creation_change"])
        self.assertEqual(-360, counts["cache_read_repartition_cost_delta"])
        self.assertEqual(-260, counts["cache_read_repartition_row_cost_delta"])
        # The independent input of 75 already binds at the candidate cc with
        # either read count. Only the increased creation explains this decrease.
        frames = frames.replace('"prompt_tokens":100', '"prompt_tokens":100,"input_tokens":75')
        counts = self.compare(frames, old, (75, 0, 30, 20, 20, 0))
        self.assertEqual(0, counts["cache_read_repartition"])

    def test_prompt_total_violation_is_independent_of_cost_direction(self):
        old = (100, 5, 40, 0, 0, 0)
        frames = '{"prompt_tokens":125}'
        self.assertEqual(1, self.compare(frames, old, (80, 8, 40, 0, 0, 0), valid=False)["prompt_invariant_violations"])
        self.assertEqual(0, self.compare(frames, old, (85, 8, 40, 0, 0, 0))["prompt_invariant_violations"])

    def test_reports_existing_prompt_shortfall_and_rejects_a_worsened_shortfall(self):
        old = (40, 1, 30, 0, 0, 0)
        frames = '{"prompt_tokens":100}'
        self.assertEqual(1, self.compare(frames, old, old)["baseline_prompt_shortfall"])
        self.assertEqual(1, self.compare(frames, old, (39, 2, 30, 0, 0, 0), valid=False)["prompt_invariant_violations"])


if __name__ == "__main__":
    unittest.main()
