<details>
<summary>gonk: 4 selected (shadow would select 2, omit 2; mode: shadow, base: origin/main)</summary>

- Mode: `shadow` (git diff: `ci` / `full_run`)
- Reason: default branch build (main)
- Base: `origin/main`
- HEAD: `6666666666`

### Changed files (1)

- `examples/terraform-app/modules/label/main.tf`

### Selected steps

| Step | App | Reason |
| --- | --- | --- |
| `go-app-test` | `go-app` | shadow mode (full pipeline executed) |
| `terraform-app-validate` | `terraform-app` | shadow mode (full pipeline executed) |
| `terraform-app-apply` | `terraform-app` | shadow mode (full pipeline executed) |
| `web-test` | `web` | shadow mode (full pipeline executed) |

### Shadow comparison

Executed full pipeline (4 steps). Change filtering would have selected 2 and omitted 2.

| Step | Would run | Reason |
| --- | --- | --- |
| `go-app-test` | omit | no changed files matched inputs |
| `terraform-app-validate` | run | matched "examples/terraform-app/modules/label/**/*.tf" (examples/terraform-app/modules/label/main.tf) |
| `terraform-app-apply` | run | matched "examples/terraform-app/modules/label/**/*.tf" (examples/terraform-app/modules/label/main.tf) |
| `web-test` | omit | no changed files matched inputs |

</details>
