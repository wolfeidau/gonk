<details>
<summary>gonk: 2 selected, 1 omitted (mode: normal, base: origin/main)</summary>

- Mode: `normal` (git diff: `ci` / `diff`)
- Base: `origin/main` (`1111111111`)
- Merge-base: `1111111111`
- HEAD: `4444444444`

### Changed files (2)

- `svc-a/main.go`
- `svc-c/main.go`

### Selected steps

| Step | App | Reason |
| --- | --- | --- |
| `svc-a-test` | `svc-a` | matched "svc-a/**" (svc-a/main.go) |
| `svc-c-test` | `svc-c` | matched "svc-c/**" (svc-c/main.go) |

### Omitted steps

| Step | App | Reason |
| --- | --- | --- |
| `svc-b-test` | `svc-b` | no changed files matched inputs |

</details>
