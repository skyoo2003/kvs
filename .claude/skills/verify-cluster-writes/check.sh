#!/usr/bin/env bash
# Checks the clustered write path: is the model still about this code, does the model behave as
# recorded, and does the real code behave as recorded. SKILL.md says how to read the output.
#
#   check.sh                                    everything
#   check.sh try Guard='"barrier"' MaxTerm=3 ...  the model alone, with settings changed
#
# Exit: 0 all as recorded (mutants broken), 1 something differs, 2 could not run.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(git -C "$here" rev-parse --show-toplevel) || exit 2
work=$root/dist/verify-cluster-writes
jar=$work/tla2tools-1.7.4.jar
jar_sha=936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88

die() { echo "CANNOT RUN: $*" >&2; exit 2; }

command -v go >/dev/null || die "go is not on PATH"
java -version >/dev/null 2>&1 || die "needs Java 11 or later on PATH"
mkdir -p "$work"
if [ ! -f "$jar" ]; then
  curl -fsSL -o "$jar.part" https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar ||
    die "could not download TLC 1.7.4"
  mv "$jar.part" "$jar"
fi
[ "$(shasum -a 256 "$jar" | cut -d' ' -f1)" = "$jar_sha" ] || die "$jar has the wrong checksum; delete it"

# model NAME INVARIANTS SETTING=VALUE... prints: holds, broken:<invariant>, or error.
model() {
  local name=$1 invariants=$2 dir=$work/$1 setting inv code
  shift 2
  rm -rf "$dir" && mkdir -p "$dir" && cp "$here/ClusterWrite.tla" "$dir/"
  grep -v '^INVARIANT' "$here/ClusterWrite.cfg" >"$dir/run.cfg"
  for setting in "$@"; do
    grep -q "^  ${setting%%=*} = " "$dir/run.cfg" || { echo "error (no setting ${setting%%=*})"; return; }
    sed "s/^  ${setting%%=*} = .*/  ${setting%%=*} = ${setting#*=}/" "$dir/run.cfg" >"$dir/new.cfg"
    mv "$dir/new.cfg" "$dir/run.cfg"
  done
  for inv in $invariants LogsAgree; do echo "INVARIANT $inv" >>"$dir/run.cfg"; done

  # TLC unpacks its standard modules into the temp directory, so runs side by side need their own.
  mkdir "$dir/tmp"
  (cd "$dir" && java -Djava.io.tmpdir="$dir/tmp" -Xmx2g -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers "${workers:-2}" \
    -metadir "$dir/states" -config run.cfg ClusterWrite.tla >"$dir/tlc.out" 2>&1)
  code=$?
  rm -rf "$dir/states" "$dir/tmp"
  case $code in
    0) echo holds ;;
    12) echo "broken:$(sed -n 's/^Error: Invariant \(.*\) is violated.*/\1/p' "$dir/tlc.out" | head -1)" ;;
    *) echo "error (TLC exit $code)" ;;
  esac
}

if [ "${1:-}" = try ]; then
  shift
  workers=4 # nothing else runs beside it
  got=$(model try "AckedWriteKept RefusedWriteHasNoEffect" "$@")
  echo "$got    $work/try/tlc.out"
  case $got in holds) exit 0 ;; broken:*) exit 1 ;; *) exit 2 ;; esac
fi
[ $# -eq 0 ] || die "unknown argument $1"

status=0
worse() { [ "$1" -gt "$status" ] && status=$1; return 0; }

echo "== Is the model still about this code?"
sync=$(sed -n 's/^Sync commit: `\([0-9a-f]*\)`.*/\1/p' "$here/SKILL.md")
# A squash merge leaves the commit out of main, but GitHub keeps serving it through the pull request.
git -C "$root" cat-file -e "$sync^{commit}" 2>/dev/null || git -C "$root" fetch -q origin "$sync" 2>/dev/null ||
  die "sync commit '$sync' is neither in this clone nor on origin"

# decl NAME: the function or method NAME, or in go.mod the line naming it, from stdin.
decl() {
  case $1 in
    */*) grep -F "$1 " ;;
    *) awk -v start="^func (\\\\([^)]*\\\\) )?$1\\\\(" '$0 ~ start { on = 1 } on { print } on && /^}/ { exit }' ;;
  esac
}

covered=$(sed -n 's/^| `\([^`]*\)` | `\([^`]*\)` |.*/\1 \2/p' "$here/SKILL.md")
[ -n "$covered" ] || die "SKILL.md has no coverage table"
changed=0
while read -r file name; do
  old=$(git -C "$root" show "$sync:$file" 2>/dev/null | decl "$name")
  new=$(decl "$name" 2>/dev/null <"$root/$file")
  [ -n "$old$new" ] || die "$name is not in $file, now or at the sync commit; fix the coverage table"
  if [ "$old" != "$new" ]; then
    changed=1
    echo "CHANGED  $file $name"
    diff <(echo "$old") <(echo "$new") | sed 's/^/         /'
  fi
done <<<"$covered"
if [ $changed = 1 ]; then
  worse 1
  echo "The results below still describe $sync. Follow 'When covered code changed' in SKILL.md."
else
  echo "ok       every covered declaration is as it was at ${sync:0:12}"
fi

# Expected outcomes. A MUTANT is a deliberately broken variant that proves the check can fail.
both="AckedWriteKept RefusedWriteHasNoEffect"
workers=4 model as-written "$both" >"$work/as-written.got" &
model no-applyMu AckedWriteKept MaxTerm=1 MaxRestarts=0 ApplyMu=FALSE >"$work/no-applyMu.got" &
model no-barrier AckedWriteKept 'Guard="none"' >"$work/no-barrier.got" &
model no-term-check AckedWriteKept 'Guard="barrier"' MaxTerm=3 MaxRestarts=0 >"$work/no-term-check.got" &
model lost-is-refused RefusedWriteHasNoEffect LostIsRefused=TRUE >"$work/lost-is-refused.got" &
model enqueue-timeout RefusedWriteHasNoEffect EnqueueTimeout=TRUE >"$work/enqueue-timeout.got" &

tests="TestConcurrentWritesAllCount TestFirstWriteAfterRestartKeepsEarlierWrites TestWriteCutOffMidwayIsNotReportedAsRefused TestWriteStalledAcrossTwoElectionsUndoesNothing TestBatchedWritesBuildOnEachOther TestABatchDoesNotHideAConflictFromAWatch TestABatchStalledAcrossTwoElectionsUndoesNothing TestAnAnswerDoesNotOutliveTheBatchItBuiltOn TestCloseLeavesNoWriteWaiting"
(cd "$root" && go test ./internal/cluster -run "^(${tests// /|})\$" -count=1 -v -timeout 120s) >"$work/tests.out" 2>&1 &
wait

report() { # NAME WANT GOT NOTE LOG
  if [ "$2" = "$3" ]; then printf 'as recorded  %-48s %s  %s\n' "$1" "$3" "$4"
  else worse 1; printf 'DIFFERS      %-48s %s, recorded as %s  %s\n' "$1" "$3" "$2" "$5"; fi
  case $3 in error*) worse 2 ;; esac
}
check_model() { report "$1" "$2" "$(cat "$work/$1.got")" "$3" "$work/$1/tlc.out"; }
check_test() {
  local got="error (did not run)"
  grep -q "^--- PASS: $1 " "$work/tests.out" && got=holds
  grep -q "^--- FAIL: $1 " "$work/tests.out" && got=broken
  report "$1" holds "$got" "" "$work/tests.out"
}

echo "== Model (ClusterWrite.tla)"
check_model as-written holds ""
check_model no-applyMu broken:AckedWriteKept MUTANT
check_model no-barrier broken:AckedWriteKept MUTANT
check_model no-term-check broken:AckedWriteKept MUTANT
check_model lost-is-refused broken:RefusedWriteHasNoEffect MUTANT
check_model enqueue-timeout broken:RefusedWriteHasNoEffect MUTANT

echo "== Real code (internal/cluster/cluster_test.go)"
for test in $tests; do check_test "$test"; done

exit $status
