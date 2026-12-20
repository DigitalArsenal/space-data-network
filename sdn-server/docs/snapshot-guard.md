# Snapshot guard: a short or doubled pull does not replace a whole catalog

A lane declared `snapshot_batches` publishes each batch as the complete dataset. The CelesTrak GP lane is one: every batch is the full catalog, and the console loads one batch. If the upstream answer is cut short, the short batch replaces everything. If a batch doubles (for example a parser upgrade re-ingesting the same raw CSV under new record CIDs into an existing `batch_id`), publishing the doubled batch ratchets `min_record_ratio` up to the doubled count and locks out every healthy batch after it.

That happened on 2026-11-20 (short pulls) and on 2026-12-19 (doubled batch):
- On 2026-11-20 every GP run of the two days before published 32,917 to 32,958 records. The 17:32 and 20:35 UTC runs got a CelesTrak answer that ended near 3.7 MB, at NORAD 63,459 and 63,416. They published 24,973 and 24,929 records, and about 8,000 objects disappeared from the catalog the console loads.
- On 2026-12-19 a parser upgrade re-parsed an already-ingested GP payload (`104a36d4`) under new CIDs in the same `batch_id`, doubling it from 33,058 to 66,114 records. Publishing the doubled batch raised the 0.95 floor to 62,809 and refused healthy 33,071-record batches for over 8 hours.

## Configuration

```yaml
publishing:
  retention:
    lanes:
      - schema: OMM.fbs
        source_name: celestrak-gp
        keep_series: 2
        snapshot_batches: true
        min_record_ratio: 0.95
        max_record_ratio: 1.5
        min_records: 31000
      - schema: MPE.fbs
        source_name: celestrak-gp
        keep_series: 2
        snapshot_batches: true
        min_record_ratio: 0.95
        max_record_ratio: 1.5
        min_records: 31000
```

`min_records` is an absolute floor beside the ratio. The ratio is measured against the newest published series, so once a short batch has been published (host-02's 2026-11-20 20:35 UTC batch of 24,929 records was the newest series on 2026-11-21) 0.95 of it would let the next short pull through. The floor does not move. The guard refuses a batch under the higher of the two.

`min_record_ratio` (in `(0, 1]`) and `max_record_ratio` (`> 1`) apply only with `snapshot_batches`. With them set, a batch holding fewer records than `min_record_ratio` x the newest published series of the lane (from another batch), or more records than `max_record_ratio` x the newest published series of the lane (including an earlier publication of the same batch), is refused:

- Nothing is exported, pinned or announced, and retention retires nothing. The lane keeps advertising the series it had.
- The batch's records stay in the store. Its publication entry is closed, so the refusal is not retried.
- Refused batches record no series, so the next batch is measured against the last batch that was published.
- The node logs one line, and the publication fails with the same text at step `snapshot guard`:

```
snapshot guard: snapshot batch "<batch>" of OMM.fbs space-data-network-02/celestrak-gp holds 24929 records, under 31298 (0.95 x 32945, the series published <time> from batch "<batch>"): REFUSED, the lane keeps advertising that series; if the source really shrank, lower or remove min_record_ratio / min_records for this lane
```

```
snapshot guard: snapshot batch "<batch>" of OMM.fbs space-data-network-02/celestrak-gp holds 66114 records, over 49587 (1.50 x 33058, the series published <time> from batch "<batch>"): REFUSED, the lane keeps advertising that series; if the source really grew, raise or remove max_record_ratio for this lane
```

When `min_records` sets the floor, the text in brackets reads `(min_records 31000)`. Unset or 0 (or `<= 1` for `max_record_ratio`) turns each part off (the default); with all off there is no guard.

## Why 0.95 and 1.5

From one run to the next the GP catalog moved by at most 37 records (0.11 percent) across the 18 runs of 11-18 to 11-20. A large launch adds a few hundred and decays remove a few. The short pulls lost 24 percent; a doubled batch adds 100 percent. At `0.95` and `1.5`, the bounds sit well outside normal catalog movement while catching both cut answers and doubled batches before they replace the live series or poison `min_record_ratio`.

If the source really shrinks by more than 5 percent or grows by more than 50 percent in one step, the lane stops publishing until an operator adjusts or removes the corresponding ratio. The log line says so.
