### ❓ 61.0s wasted

3 steps rebuilt with no input change dcd can find. dcd does not reproduce BuildKit's cache key and will not invent a reason; the evidence is below.

<details><summary>Step detail</summary>

| # | stage | instruction | status | time |
|---|---|---|---|---|
| 1 | builder | `FROM golang:1.23` | cached | 0s |
| 2 | builder | `COPY go.mod go.sum ./` | miss | 300ms |
| 3 | builder | `RUN go mod download` | miss | 38.0s |
| 4 | builder | `RUN go build ./...` | miss | 22.7s |

</details>

