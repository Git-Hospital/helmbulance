# GitHub Action

The Action runs Helmbulance on a chart in your repository and writes the report to the job summary.

On each run it:
1. builds Helmbulance from the Action's own source, at the commit you pin;
2. installs kind v0.33.0, kubectl v1.37.1 and helm v4.3.0, each pinned by checksum;
3. runs `helmbulance test` in a throwaway kind cluster on the runner.

## Status: experimental

The Action passes fewer options than the CLI, and that changes what it can find ([#48](https://github.com/Git-Hospital/helmbulance/issues/48)):

- **No install-only values.** The Action has no `--set` input, and the files in `values` are given both at install and in the upgrade. So `upgrade-without-values` cannot find a value the upgrade leaves out. HB-UV-002 can still come from the values files alone, when an upgrade from them renders other Secret values than the control. Run the CLI with `--set` for install-only values.

Use it on your own charts and read the report, not only the exit code.

## Usage

```yaml
name: Helmbulance

on:
  pull_request:

permissions:
  contents: read

jobs:
  helmbulance:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with:
          persist-credentials: false
      - uses: Git-Hospital/helmbulance@174c1b4ebe4607272e85cc3fadd782e45f3aae72 # v0.1.0
        with:
          chart: ./chart
          values: |
            ci/values.yaml
```

Pin the Action to the full commit SHA of a release tag, with the tag in a comment, as for `actions/checkout` above. `v0.1.0` is commit `174c1b4`.

## Inputs

| Input | Default | Meaning |
|---|---|---|
| `chart` | `./chart` | Path to the chart directory, relative to the workspace. |
| `values` | | Values files, one per line. |
| `scenarios` | | Scenarios to run, one per line. Empty runs the default set. |
| `from` | | Chart that `chart-upgrade` and `zero-downtime` upgrade from: a path, or with `allow-remote` a `repo/chart`, `oci://…` or URL reference. |
| `allow-remote` | `false` | `true` lets `chart` and `from` name a chart from a repository, OCI registry or URL. Without it such a reference ends the run with exit 2. |
| `from-version` | | Version to upgrade from. Setting it enables `chart-upgrade` and `rollback`. For a local `chart`, also set `from` to the earlier chart; without it the run stops with exit 2, because helm ignores the version of a path. |
| `traffic-target` | | Where `zero-downtime` sends its requests, `service:port`. Empty picks the Service port that looks most like plain HTTP. |
| `traffic-path` | | The path `zero-downtime` requests; it must answer 2xx. Empty means `/`. |
| `expected-rotation` | | Secret keys the chart changes on purpose, one `secret/key` pattern per line, globs allowed (`'*-webhook-tls/*'`). They are named in the summary, not reported. |
| `timeout` | `10m` | Timeout for each install or upgrade. Every scenario installs for itself, so a chart that never becomes ready can wait it out many times and run past the job's `timeout-minutes`. |
| `run-timeout` | | Since v0.1.1. Limit for the whole run, such as `30m`; a negative value is refused. When it is reached, the scenario running is cut short, the rest are `INCONCLUSIVE` "not run", and cleanup and the report still happen. Set it about 12 minutes below the job's `timeout-minutes`: cleanup has its own 10 minute limit. When the job limit is reached first, the Action passes the runner's first signal on to Helmbulance, which stops the scenario running, writes the report and starts cleanup. The runner ends the step about 10 s later, so cleanup may not finish; if Helmbulance is ended before it writes the report, the report is the one written after the last scenario that finished, with `"complete": false` (#164). The Action's own summary and outputs may not run then; upload `report-dir` in a step with `if: always()` to keep the file. That this step runs after a job-limit cancel has not been tried on Actions. |
| `report-dir` | `helmbulance-report` | Where `report.md`, `report.json` and `report.sarif` are written. |
| `fail-on` | `findings` | `findings` fails the step on exit 1, 2 or 3. `error` fails only on 2 or 3. `never` always passes; read the `exit-code` output. |

There is no input for `--set` on purpose. Values given on the command line end up in logs. Put test values in a values file instead.

## Outputs

| Output | Meaning |
|---|---|
| `exit-code` | 0 clean, 1 findings, 2 error, 3 incomplete. |
| `verdict` | `PASS`, `FAIL`, `ERROR` or `INCONCLUSIVE`, from the exit code. |
| `report-dir` | The directory with `report.md`, `report.json` and `report.sarif`, for example to upload them as an artifact. |

## Security notes

- **Runners:** the Action needs a Linux runner with Docker, on x64 or arm64. This repository's CI runs it on both (`ubuntu-24.04` and `ubuntu-24.04-arm`). It stops with an error before installing anything when the OS is not Linux or `docker info` fails.
  - On a self-hosted runner it prints a warning. kind runs privileged containers on that machine, so use an ephemeral runner.
- **Go toolchain:** the Action installs Go, at the version in this repository's `go.mod`, with `actions/setup-go`. That Go stays on `PATH`, with `GOROOT` set, for the rest of your job. kind, kubectl and helm go into a private directory and do not change your `PATH`.
- **Other clusters:** before Helmbulance starts, the Action drops the variables that could point helm or kubectl at another cluster: `HELM_KUBE*`, `HELM_DRIVER*`, `KUBECONFIG` and `HELM_NAMESPACE`. The log names the variables it dropped, never their values. The CLI passes helm, kind and kubectl only an allowlist of variables as well, so this is a second layer.
- **Chart trust:** run it on your own charts. Third-party charts are not isolated yet (#5), so `allow-remote` is off by default. Turn it on only for a chart you trust, for example your own published chart as `from`.
- **Triggers:** use `pull_request`, not `pull_request_target`. Keep `contents: read`, and give the job no secrets.
- **Report size:** the job summary holds up to 1 MiB per step. A longer report is truncated there, and the full report stays in `report-dir`.
