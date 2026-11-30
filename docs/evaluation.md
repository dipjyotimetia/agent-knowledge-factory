# Evaluation

The factory is successful when a targeted task gets better after a reviewed knowledge change, and previously passing critical tasks do not get worse.

The MVP dataset is `examples/banking/tests/cases.json`: 10 documentation gaps, 5 contradictions, and 5 negative cases. Golden answers and sentinels stay out of `evaluations.CuratorPrompt`. On the stale fixture the critical dedupe case fails. After the reviewed edit it passes, and critical cases that already passed must still pass.

Metrics and the case file are added with KF-09. The banking loop in KF-10 records before and after for the movement-event dedupe task.

KF-34 adds a retrieval ranking benchmark, `examples/banking/tests/retrieval-cases.json` (39 labelled queries over `retrieval-corpus`, with a held-out split, no-answer cases and forbidden URIs). It measures which pages come back and in what order. It does not measure whether an agent answers correctly, which is the job of `cases.json` and, later, replay evaluation. Run it with `go test ./internal/retrieval -run '^Test34DBenchmarkReport$' -count=1 -v`. See [Retrieval](runbooks/retrieval.md#benchmark) for the metrics, the denominators, the measured results and their limits.
