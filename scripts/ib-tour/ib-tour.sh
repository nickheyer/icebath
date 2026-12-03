#!/bin/sh
set -eu

here=$(cd "$(dirname "$0")" && pwd -P)
if ! command -v python3 >/dev/null 2>&1; then
	echo "The tour needs python3, which this computer lacks." >&2
	exit 1
fi
cd "$here"
PYTHONDONTWRITEBYTECODE=1 exec python3 -m tour
