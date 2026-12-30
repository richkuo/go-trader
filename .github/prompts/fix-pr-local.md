Repository-specific additions for go-trader, appended to the shared fix instructions above.

The no-execution ban covers backtests as well: do NOT run backtests, optimizers, tuning runs, or parity harnesses. CI runs the Go build, go test, and pytest on the pull request separately.

Run gofmt on every Go file you edit.

Never add a new unit test, except in a case that the Testing section of CLAUDE.md allows. That repository exception replaces the shared unit test ban for those cases only. Any other new test must be an integration test. Write each test change as code, without running it.
