# REVIEW.md

- Prioritize public API and behavioral contract regressions (see Operation Contracts in `AGENTS.md`), downstream compatibility breaks for `ringo` and `apple-music-downloader`, legacy `identity.json`/`session.json` compatibility, concurrency/race or OS audio/capture defects, silent error swallowing, and media container/tag/lyrics interop bugs.
- Flag existing test expectations weakened or rewritten to hide behavioral changes without stated intent; for fixes, check that regression tests fail on the observable outcome before the fix.
- Do not report anything `scripts/ci-check.sh` already enforces, untouched pre-existing issues, style/naming nits, or speculative defensive edge cases requiring contrived call sequences.
- Cite `file:line`, group same-class defects, keep re-reviews scoped to prior blockers, and start with the actionable count.
