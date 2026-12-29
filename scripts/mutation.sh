#!/usr/bin/env bash
# Mutation report: gremlins changes the code in small ways (a < into a <=, a == into a !=) and
# counts how many of the changes the unit tests notice. A change no test notices is a place where
# the code could be wrong with every unit test green. Prints a Markdown table.
#
#   scripts/mutation.sh [directory for the results]        everything, then the report
#   scripts/mutation.sh -shard 1/3 <directory>             one third of the files, no report
#   scripts/mutation.sh -report 3 <directory>              the report of three shards
#
# Report only: the exit code says whether gremlins ran, not how good the score is. One run per
# package, because a run on the whole module counts tested packages as not covered.
#
# -shard needs Go, -report needs jq, and the whole run needs both.
set -euo pipefail

usage() {
  sed -n 's/^#   //p' "$0" >&2
  exit 2
}

GREMLINS_VERSION=v0.6.0
# gremlins gives a mutant as long as its first run of the unchanged tests took, times this. A mutant
# needs a rebuild and that first run may not, so the default leaves too little: with a warm build
# cache every mutant came out as "timed out".
TIMEOUT_COEFFICIENT=30

# deal <shards> <package directory> prints "shard file" for every Go file gremlins changes there.
# The largest file goes first, each to the shard with the fewest bytes so far: internal/scenario
# takes most of the time, so its files have to be spread and not only the packages.
deal() {
  local file
  for file in "$2"/*.go; do
    case $file in *_test.go) continue ;; esac
    echo "$(wc -c < "$file") ${file##*/}"
  done | sort -k1,1nr -k2 | awk -v n="$1" '{
    to = 1
    for (i = 2; i <= n; i++) if (load[i] < load[to]) to = i
    load[to] += $1
    print to, $2
  }'
}

# run_shard <i> <n> <directory> writes the JSON results to <directory>/shard-<i>-of-<n>.
run_shard() {
  local i=$1 n=$2 out=$3/shard-$1-of-$2 try module pkg name tests dir rel json file to exclude mine root
  rm -rf "$out"
  mkdir -p "$out"
  bin=$(mktemp -d) # not local: the trap runs after the function
  trap 'rm -rf "$bin"' EXIT
  # go has no retry of its own: sum.golang.org once answered with a stream error and failed the job
  # (7 December).
  for try in 1 2 3; do
    GOBIN="$bin" go install "github.com/go-gremlins/gremlins/cmd/gremlins@$GREMLINS_VERSION" && break
    [ "$try" = 3 ] && exit 1
    sleep 10
  done

  # The unit tests must pass as they are. This also builds everything, so that the first run of each
  # package below measures the tests and not a cold build.
  go test -count=1 ./... > "$out/baseline.log" 2>&1 || { cat "$out/baseline.log" >&2; exit 1; }

  module=$(go list -m)
  go list -f '{{.ImportPath}} {{.Name}} {{len .TestGoFiles}} {{.Dir}}' ./... > "$out/go-list"
  while read -r pkg name tests dir; do
    rel=${pkg#"$module"/}
    echo "$rel $tests" >> "$out/packages"
    [ "$tests" = 0 ] && continue
    # gremlins also walks the packages below this one; they have a turn of their own.
    exclude=(--exclude-files /) mine=0
    # In a file and not a pipe, so that a failure stops the script.
    deal "$n" "$dir" > "$out/deal"
    while read -r to file; do
      if [ "$to" = "$i" ]; then
        mine=$((mine + 1))
      else
        exclude+=(--exclude-files "^${file//./\\.}\$")
      fi
    done < "$out/deal"
    [ "$mine" = 0 ] && continue
    echo "$rel: $mine files" >&2
    json="$out/${rel//\//_}.json"
    # gremlins finds the package to test by its name in the path. For a main package it finds none,
    # runs a "go test" that cannot work, and counts every mutant as killed. So those are tested in a
    # copy, where the package has the name of its directory.
    root=.
    if [ "$name" = main ]; then
      root=$bin/src
      if [ ! -d "$root" ]; then
        mkdir "$root"
        tar -cf - --exclude ./.git . | tar -xf - -C "$root"
      fi
      sed -i.orig "s/^package main\$/package ${dir##*/}/" "$root/$rel"/*.go
    fi
    # Any other package whose name is not in its path would get the same false score, and so would a
    # main package that sed did not rename.
    name=$(cd "$root" && go list -f '{{.Name}}' "./$rel")
    [[ $rel = *"$name" ]] || { echo "$rel: gremlins cannot find package $name by its path" >&2; exit 1; }
    # -count=1: a cached test result would make that first run take no time at all.
    (cd "$root" && GOFLAGS="${GOFLAGS:-} -count=1" "$bin/gremlins" unleash --timeout-coefficient "$TIMEOUT_COEFFICIENT" \
      "${exclude[@]}" --output "$json" "./$rel" > "${json%.json}.log" 2>&1 < /dev/null) ||
      { cat "${json%.json}.log" >&2; exit 1; }
    # gremlins writes no JSON when the files have nothing to change.
    if [ ! -s "$json" ]; then
      grep -q "No results to report" "${json%.json}.log" || { cat "${json%.json}.log" >&2; exit 1; }
    fi
  done < "$out/go-list"
  touch "$out/done"
}

# report <n> <directory> adds the shards up and prints the Markdown.
report() {
  local n=$1 out=$2 i rel tests json files
  for ((i = 1; i <= n; i++)); do
    [ -e "$out/shard-$i-of-$n/done" ] || { echo "shard $i/$n has no complete result in $out" >&2; exit 1; }
  done
  : > "$out/lived.md"
  echo "### Mutation report"
  echo
  echo "Small changes to the code that the unit tests notice (killed) or do not (lived)."
  echo
  echo "| Package | Killed | Lived | Timed out | Not covered by a unit test |"
  echo "|---|---|---|---|---|"
  while read -r rel tests; do
    if [ "$tests" = 0 ]; then
      echo "| $rel | no unit tests | | | |"
      continue
    fi
    files=()
    for ((i = 1; i <= n; i++)); do
      json="$out/shard-$i-of-$n/${rel//\//_}.json"
      [ -s "$json" ] && files+=("$json")
    done
    [ ${#files[@]} = 0 ] && { echo "| $rel | 0 | 0 | 0 | 0 |"; continue; }
    jq -rs --arg rel "$rel" '
      ([.[].files[]?.mutations[]? | select(.status == "TIMED OUT")] | length) as $timedout
      | "| \($rel) | \(map(.mutants_killed) | add) | \(map(.mutants_lived) | add) | \($timedout) | \(map(.mutants_not_covered) | add) |"' "${files[@]}"
    jq -r --arg rel "$rel" '
      .files[]? | .file_name as $file | .mutations[] | select(.status == "LIVED")
      | "- `\($rel)/\($file):\(.line)` \(.type)"' "${files[@]}" >> "$out/lived.md"
  done < "$out/shard-1-of-$n/packages"

  echo
  echo "Lived:"
  echo
  if [ -s "$out/lived.md" ]; then
    sort -t: -k1,1 -k2,2n "$out/lived.md"
  else
    echo "none"
  fi
}

mode=all shard=1/1
case ${1:-} in
  -shard) mode=shard shard=${2:-}; [ $# = 3 ] || usage; shift 2 ;;
  -report) mode=report shard=1/${2:-}; [ $# = 3 ] || usage; shift 2 ;;
  -*) usage ;;
esac
[[ $shard =~ ^([1-9][0-9]*)/([1-9][0-9]*)$ ]] && [ "${BASH_REMATCH[1]}" -le "${BASH_REMATCH[2]}" ] || usage
i=${BASH_REMATCH[1]} n=${BASH_REMATCH[2]}

out=${1:-$(mktemp -d)}
mkdir -p "$out"
out=$(cd "$out" && pwd)
cd "$(dirname "$0")/.."

[ "$mode" = report ] || run_shard "$i" "$n" "$out"
[ "$mode" = shard ] || report "$n" "$out"
