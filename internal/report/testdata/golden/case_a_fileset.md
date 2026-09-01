### ⏱ 44.5s wasted

Cache broke at step 3 of 5 steps — 2 later steps rebuilt as a result.

**Root cause:** step 3's build context changed

The files step 3 sends changed, so it rebuilt and so did every step after it in stage 0. 311 of the 313 changed paths are build artifacts that do not belong in the image at all; excluding them would have kept this step cached.

| path | change | |
|---|---|---|
| `dist/` | 308 files | build output |
| `.next/cache/` | 3 files | build output |
| `README.md` | content |  |
| `src/api/client.ts` | content |  |

**Fix**

```
dist/
.next/
```

<details><summary>Step detail</summary>

| # | stage | instruction | status | time |
|---|---|---|---|---|
| 1 | (unnamed stage) | `FROM node:20` | cached | 0s |
| 2 | (unnamed stage) | `WORKDIR /app` | cached | 0s |
| 3 | (unnamed stage) | `COPY . .` | **MISS (root)** | 1.2s |
| 4 | (unnamed stage) | `RUN npm ci` | miss | 39.0s |
| 5 | (unnamed stage) | `RUN npm run build` | miss | 4.3s |

</details>

