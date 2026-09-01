### ℹ️ First build recorded

No baseline for this series yet, so there is nothing to compare against. This build's snapshot becomes the baseline for the next one.

<details><summary>3 static findings</summary>

- **COPY . . precedes RUN npm ci** — Any source edit will reinstall all dependencies.
- **FROM node:20 uses a mutable tag** — Currently resolves to sha256:c7e9f4a2. When this tag moves upstream, every layer in the stage rebuilds. dcd will flag it.
- **no .dockerignore — dist/ (308 files) is being sent** — Build output in the context invalidates every COPY that includes it.

</details>
