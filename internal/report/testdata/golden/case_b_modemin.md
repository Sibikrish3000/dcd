### ⚠️ 98.0s wasted

--cache-to mode=min (the default, because mode= was omitted) exports only the final layer.

**Root cause:** --cache-to mode=min (the default, because mode= was omitted) exports only the final layer

mode=min exports the final image layer and nothing else, so no intermediate step can ever be restored from this cache — and min is the default, which means omitting mode= entirely has the same effect as asking for it. Until this is mode=max, a step missing says nothing about the Dockerfile.

**Suggested fix (review before applying)**

```
--cache-to type=gha,mode=max
```

<details><summary>2 static findings</summary>

- **COPY . . precedes RUN pip install -r requirements.txt** — Copy requirements.txt alone first, install, then copy source.
- **apt-get install -y curl (unpinned)** — Contents change silently upstream.

</details>
