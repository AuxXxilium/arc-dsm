#!/bin/bash

#
# Copyright (C) 2025 AuxXxilium <https://github.com/AuxXxilium>
#
# This is free software, licensed under the MIT License.
# See /LICENSE for more information.
#

# Reads Synology's new and swapped PATs into dsm/, files/ and modules/ and
# pushes them: see updater/README.md. "./update.sh -dry-run" only shows them.

set -e

cd "$(dirname "$0")"

export GIT_AUTHOR_NAME="AuxXxilium" GIT_AUTHOR_EMAIL="info@auxxxilium.tech"
export GIT_COMMITTER_NAME="AuxXxilium" GIT_COMMITTER_EMAIL="info@auxxxilium.tech"

BIN="$(mktemp -d)"
trap 'rm -rf "${BIN}"' EXIT
(cd updater && go build -buildvcs=false -o "${BIN}/updater" .)
"${BIN}/updater" "$@"
