-- Readings from plans without a 5-hour limit.
--
-- Some plans no longer have a session window. Their /usage panel shows the
-- weekly gauges and no "Current session" block, and the usage endpoint sends
-- five_hour as null. Until the extractor learned to tell that apart from a
-- capture that missed the block, every such poll was stored with
-- parse_ok = 0 even though its weekly reading was good, and every consumer
-- fell back to the last reading that still had a session in it.
--
-- This marks those rows as the good readings they were. The test is the one
-- the bundled extractor now applies: the stored capture shows the panel's
-- tab bar, then the weekly block, with no gauge ('%') in between. A capture
-- that lost the top of the panel has no tab bar and stays failed, which is
-- what keeps the old truncation failures out of this.
--
-- Only rows whose weekly reading parsed are touched; the session columns stay
-- NULL, which every per-bucket reader already treats as no reading.
--
-- The dumps are looked up from the failed rows, not scanned, because short-lived
-- commands run migrations too.
UPDATE usage_observations
SET parse_ok = 1
WHERE parse_ok = 0
  AND session_pct IS NULL
  AND week_pct IS NOT NULL
  AND week_reset_ts IS NOT NULL
  AND EXISTS (
      SELECT 1
      FROM (SELECT payload,
                   instr(payload, 'Settings')     AS s,
                   instr(payload, 'Stats')        AS a,
                   instr(payload, 'Current week') AS b
            FROM raw_dumps
            WHERE raw_dumps.id = usage_observations.raw_dump_id)
      WHERE s > 0 AND a > s AND b > a
        AND instr(substr(payload, a, b - a), '%') = 0
  );
