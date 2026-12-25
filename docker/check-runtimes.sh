#!/usr/bin/env bash
# Says when the Deno or the gVisor of the Dockerfile must be updated: Dependabot follows neither.
# It fails if Deno has a published vulnerability, or if either is over 30 days old while a newer
# release exists. Needs gh, with any token, curl and jq.
#
#     bash docker/check-runtimes.sh
set -euo pipefail
cd "$(dirname "$0")/.."

gvisor=$(sed -n 's/^ARG GVISOR=//p' Dockerfile)
deno=$(sed -n 's/^ARG DENO=//p' Dockerfile)
old=$(date --utc --date '30 days ago' +%Y%m%d)
failed=0

fail() {
  echo "::error file=Dockerfile::$1"
  failed=1
}

known=$(gh api "advisories?ecosystem=rust&affects=deno@${deno#v}&per_page=100" --jq '.[] | "\(.ghsa_id) (\(.severity)) \(.summary)"')
if [ -n "$known" ]; then
  fail "Deno $deno has published vulnerabilities: ${known//$'\n'/; }"
fi

newest=$(curl --fail --silent --show-error https://dl.deno.land/release-latest.txt)
released=$(gh api "repos/denoland/deno/releases/tags/$deno" --jq '.published_at[:10] | gsub("-"; "")')
echo "Deno: $deno of $released, the newest is $newest"
if [ "$newest" != "$deno" ] && [ "$released" -lt "$old" ]; then
  fail "Deno $deno is over 30 days old: $newest is out"
fi

# Google publishes no list of vulnerabilities by version: only the age is known. The names of the
# releases are dates, and those from the pinned one on are listed.
newest=$(curl --fail --silent --show-error --get https://storage.googleapis.com/storage/v1/b/gvisor/o \
  --data-urlencode prefix=releases/release/2 --data-urlencode delimiter=/ --data-urlencode "startOffset=releases/release/$gvisor/" |
  jq --raw-output '.prefixes[] | split("/")[2] | select(contains("."))' | sort --version-sort | tail -1)
echo "gVisor: $gvisor, the newest is $newest"
if [ "$newest" != "$gvisor" ] && [ "${gvisor%.*}" -lt "$old" ]; then
  fail "gVisor $gvisor is over 30 days old: $newest is out"
fi
exit "$failed"
