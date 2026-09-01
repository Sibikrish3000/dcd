# VHS tape for docs/demo.gif — https://github.com/charmbracelet/vhs
#
# Records a real `dcd build` invocation against a real BuildKit builder
# (docker-container driver, so a local `dcd-oracle` builder must already
# exist: `docker buildx create --name dcd-oracle --driver docker-container
# --bootstrap`). Nothing here is a mock: the second build's diagnosis is
# BuildKit's own cache decision, diffed against the first build's snapshot.
#
# The fixture built and diffed here lives in docs/demo-app/ — a tiny,
# throwaway Node Dockerfile checked in purely so this recording is
# reproducible and auditable. .demo/ is scratch: the compiled dcd binary
# and its history store for this recording, never committed.
#
# Run from the repo root:
#   go build -o .demo/dcd ./cmd/dcd
#   rm -rf .demo/state
#   git checkout -- docs/demo-app/index.js   # undo the previous recording's edit
#   vhs docs/demo.tape

Output docs/demo.gif

Set Shell "bash"
Set FontSize 16
Set Width 1200
Set Height 720
Set Padding 20
Set Theme "Dracula"

Type `export PATH="$PWD/.demo:$PATH"; export XDG_STATE_HOME="$PWD/.demo/state"; cd docs/demo-app`
Enter
Sleep 500ms
Type `clear`
Enter

Type `cat Dockerfile`
Enter
Sleep 2s

Type `dcd build . -- --builder dcd-oracle 2>/dev/null`
Enter
Sleep 6s

Type `echo "console.log('hello v2 - $(date +%s%N)');" > index.js`
Enter
Sleep 1s

Type `dcd build . -- --builder dcd-oracle 2>/dev/null`
Enter
Sleep 7s
