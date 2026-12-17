#!/usr/bin/env bash
# Copyright 2026 Hyperbolic Labs, Inc.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Lists how the exported Go API of the working tree changed since BASE, a git
# revision, and exits 1 when a change is incompatible.
# Usage: hack/api-diff.sh [BASE]
#
# This answers what a pull request changes, so it compares with the pull
# request's base. What a release changes is gorelease's question (make
# api-check, make release-version), which compares with the last release.

set -euo pipefail

base=${1:-origin/main}
root=$(git rev-parse --show-toplevel)
apidiff=(go tool -modfile="$root/internal/tools/go.mod" apidiff)
module=$(go -C "$root" list -m)

tmp=$(mktemp -d)
cleanup() {
	git -C "$root" worktree remove --force "$tmp/base" >/dev/null 2>&1 || true
	rm -rf "$tmp"
}
trap cleanup EXIT

git -C "$root" worktree add --detach --quiet "$tmp/base" "$base"
(cd "$tmp/base" && "${apidiff[@]}" -m -w "$tmp/base.api" "$module")
(cd "$root" && "${apidiff[@]}" -m -w "$tmp/head.api" "$module")

report=$("${apidiff[@]}" -m "$tmp/base.api" "$tmp/head.api")
if [ -z "$report" ]; then
	echo "The exported Go API did not change since $base."
	exit 0
fi
echo "$report"

# apidiff exits 0 whatever it finds, so an incompatible change is found here.
if [ -n "$("${apidiff[@]}" -m -incompatible "$tmp/base.api" "$tmp/head.api")" ]; then
	exit 1
fi
