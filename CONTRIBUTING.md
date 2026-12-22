# Contributing to seenzus Gateway

在源码仓提交普通 Issue 和 PR。安全问题请按 [SECURITY.md](SECURITY.md) 私下报告。

Open issues and pull requests against [the source repository](https://github.com/neuron-future/seenzus-gateway). Include the version, platform, installation mode and a minimal example with synthetic data. Follow [SECURITY.md](SECURITY.md) for private reports.

1. Branch from current `main`. Keep each PR focused and explain the user-visible change, risks and rollback. Add regression tests and update both languages when changing the home page.
2. Follow [the development guide](docs/DEVELOPMENT.md). Use a disposable test environment. Run the relevant checks below and list any skipped checks in the PR.

   ```sh
   npm --prefix web ci
   npm --prefix web run build
   go mod verify
   go vet ./...
   go test -count=1 ./...
   python -B scripts/check_compliance.py --source-only
   ```

3. Keep credentials, local configuration, production logs and release artifacts out of commits. CI runs on Linux, Windows and macOS. Maintainers review workflow changes before approving external runs.

Submit only code you have the right to contribute under [Apache-2.0](LICENSE). Preserve upstream notices and identify modified upstream files. For dependency changes update lockfiles, [notices](THIRD_PARTY_NOTICES.txt) and reviewed license digests. Document corresponding source delivery for redistributed components. Official builds and OTA publication are reserved for release maintainers.
