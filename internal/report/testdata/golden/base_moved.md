### ⏱ 64.0s wasted

Cache broke at step 1 of 6 steps — 4 later steps rebuilt as a result.

**Root cause:** base image node:20 moved upstream

node:20 was republished upstream: the tag is unchanged but it now resolves to a different image. Stage builder rebuilds from its FROM onward, and nothing in your Dockerfile caused it. This is the expected cost of tracking a mutable tag; pinning by digest trades it against picking up security updates automatically.

| ref | was | now |
|---|---|---|
| `node:20` | `sha256:c7e9f4a2b1d3` | `sha256:91b3de085faa` |

<details><summary>Step detail</summary>

| # | stage | instruction | status | time |
|---|---|---|---|---|
| 1 | builder | `FROM node:20` | **MISS (root)** | 6.0s |
| 2 | builder | `WORKDIR /app` | miss | 100ms |
| 3 | builder | `COPY package*.json ./` | miss | 200ms |
| 4 | builder | `RUN npm ci` | miss | 41.0s |
| 5 | builder | `RUN npm run build` | miss | 22.7s |
| 6 | builder | `CMD ["node","dist/main.js"]` | cached | 0s |

</details>

