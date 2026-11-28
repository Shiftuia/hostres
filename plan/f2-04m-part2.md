# 4m Part 2: implementer (Gemini 4 Neon). Do not edit `acceptance/`.

Implement `plan/f2-04m-design.md`, amended by `docs/reviews/0021-f2-step4m-design-review.md`, so that `acceptance/` passes.
- Delete the release code from recovery; do not wrap it in new conditions.
- Report the net non-test line delta. It should be clearly negative.
- If a test contradicts D-102, stop and ask.
- Run `make check` three times. Commit and push `f2-step4`.
