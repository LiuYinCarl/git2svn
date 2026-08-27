#!/usr/bin/env bash
# verify-git2svn.sh — verify a git2svn conversion produced by git2svn.sh.
#
# For each (svn-revision, git-sha) pair in the map file it checks that the SVN
# tree at that revision matches the git tree exactly:
#   1. file names (git tracks no empty dirs; svn dirs are ignored)
#   2. svn:executable properties vs git 100755 modes
#   3. file contents (all files at HEAD; a bounded sample per checked revision)
#
# Usage:
#   verify-git2svn.sh <git-repo> <svn-base-url> <map-file> [scope]
#
#   scope   all   = every revision in the map file (slow: full content check)
#           head  = only the latest revision (default)
#           N     = N randomly sampled revisions (tree+props, sampled contents)
#           0<f 1 = fraction of revisions sampled
#
# Exit status: 0 if everything matches, 1 if any mismatch is found.
set -u

GIT_REPO="$1"
SVN_BASE="$2"
MAP="$3"
SCOPE="${4:-head}"

command -v svn >/dev/null 2>&1 || { echo "ERROR: svn not found"; exit 2; }

cd "$GIT_REPO" || { echo "ERROR: cannot cd $GIT_REPO"; exit 2; }

[ -s "$MAP" ] || { echo "ERROR: map file empty: $MAP"; exit 2; }

# --- select revisions ---
TOTAL=$(wc -l < "$MAP")
case "$SCOPE" in
    all)  REVS=$(cut -f1 "$MAP") ;;
    head) REVS=$(tail -1 "$MAP" | cut -f1) ;;
    *)
        if [ "$SCOPE" = "${SCOPE#*[0-9]}" ]; then
            echo "ERROR: bad scope '$SCOPE'"; exit 2
        fi
        if awk "BEGIN{exit !($SCOPE>0 && $SCOPE<1)}"; then
            N=$(awk -v t="$TOTAL" -v f="$SCOPE" 'BEGIN{printf "%d", t*f}')
        else
            N=$SCOPE
        fi
        # sample N random distinct revs from the map (no shuf on macOS -> awk)
        REVS=$(awk -v n="$N" -v t="$TOTAL" 'BEGIN{srand()} {r=$1; a[NR]=r} END{for(i=0;i<n && i<t;i++){k=int(rand()*t)+1; if(!seen[k]++) print a[k]}}' "$MAP")
        ;;
esac

fail=0
checked=0
for rev in $REVS; do
    sha=$(awk -v r="$rev" '$1==r{print $2; exit}' "$MAP")
    checked=$((checked+1))
    tree_ok=1

    git ls-tree -r --name-only "$sha" | sort > /tmp/v.gtree
    svn ls -R "$SVN_BASE/trunk@$rev" 2>/dev/null | grep -v '/$' | sort > /tmp/v.stree
    if ! diff -q /tmp/v.gtree /tmp/v.stree >/dev/null; then
        echo "MISMATCH r$rev ($sha): file tree differs"
        diff /tmp/v.gtree /tmp/v.stree | head -20
        tree_ok=0
        fail=1
    fi

    git ls-tree -r "$sha" | awk '$1==100755{print $4}' | sort > /tmp/v.gexec
    svn propget -R svn:executable "$SVN_BASE/trunk@$rev" 2>/dev/null | sed "s#^$SVN_BASE/trunk/##; s/ - \*$//" | sort > /tmp/v.sexec
    if ! diff -q /tmp/v.gexec /tmp/v.sexec >/dev/null; then
        echo "MISMATCH r$rev ($sha): executable props differ"
        diff /tmp/v.gexec /tmp/v.sexec | head -20
        fail=1
    fi

    # --- contents ---
    if [ "$SCOPE" = "head" ]; then
        files=$(cat /tmp/v.gtree)
    else
        # sample up to 25 files per revision
        files=$(awk 'BEGIN{srand()} {a[NR]=$0} END{for(i=0;i<25 && i<NR;i++){k=int(rand()*NR)+1; if(!s[k]++) print a[k]}}' /tmp/v.gtree)
    fi
    while read -r f; do
        [ -n "$f" ] || continue
        svn cat "$SVN_BASE/trunk/$f@$rev" > /tmp/v.scat 2>/dev/null
        git -C "$GIT_REPO" show "$sha:$f" > /tmp/v.gcat 2>/dev/null
        if ! cmp -s /tmp/v.scat /tmp/v.gcat; then
            echo "MISMATCH r$rev ($sha): content of $f differs"
            fail=1
        fi
    done < <(printf '%s\n' "$files")
done

echo "checked $checked revision(s) against $TOTAL in map"
if [ "$fail" = 0 ]; then
    echo "ALL CHECKS PASSED"
    exit 0
fi
echo "MISMATCHES FOUND"
exit 1
