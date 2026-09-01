### ⏱ 78.1s wasted

Cache broke at step 4 of 9 steps — 5 later steps rebuilt as a result.

**Root cause:** build arg NPM_FLAGS changed

Build arg NPM_FLAGS changed, and step 4 is in its scope. The instruction text is identical — it is the expanded value that moved, so this step and everything after it in stage builder rebuilt.

| build arg | before | after |
|---|---|---|
| `NPM_FLAGS` | `(unset)` | `--legacy-peer-deps` |

<details><summary>Step detail</summary>

| # | stage | instruction | status | time |
|---|---|---|---|---|
| 1 | builder | `FROM node:20` | cached | 0s |
| 2 | builder | `WORKDIR /app` | cached | 0s |
| 3 | builder | `COPY package*.json ./` | cached | 0s |
| 4 | builder | `RUN npm ci` | **MISS (root)** | 41.3s |
| 5 | builder | `COPY . .` | miss | 400ms |
| 6 | builder | `RUN npm run build` | miss | 28.9s |
| 7 | runtime | `FROM node:20-alpine` | cached | 0s |
| 8 | runtime | `COPY --from=builder /app/dist ./dist` | miss | 200ms |
| 9 | runtime | `RUN npm ci --omit=dev` | miss | 7.3s |

</details>

