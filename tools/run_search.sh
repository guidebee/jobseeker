#!/bin/bash
# run_search.sh <person>: ask the cloud computer to run the job search now. It only leaves a request; it starts nothing here.
[ "$#" -eq 1 ] && [ "$1" = james ] || { echo "usage: run_search.sh james" >&2; exit 2; }
HERE="$(cd "$(dirname "$0")" && { pwd -W 2>/dev/null || pwd; })"      # -W: a Windows path, which python understands in every shell
exec python "$HERE/cloud/cloud_search.py" "$HERE/settings/cloud-$1.json" request
