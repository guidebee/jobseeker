#!/bin/bash
# run_search.sh <person>: ask the cloud computer to run the job search now. It only leaves a request; it starts nothing here.
[ "$#" -eq 1 ] && [ "$1" = james ] || { echo "usage: run_search.sh james" >&2; exit 2; }
exec python "$(cd "$(dirname "$0")" && pwd)/cloud/cloud_search.py" "$(cd "$(dirname "$0")" && pwd)/settings/cloud-$1.json" request
