#!/usr/bin/env bash
# verify-git2svn.sh — verify a git2svn conversion produced by git2svn.
#
# For each (svn-revision, git-sha) pair in the map file it checks that the SVN
# tree at that revision matches the git tree exactly:
#   1. file names (git tracks no empty dirs; svn dirs are ignored)
#   2. svn:executable properties vs git 100755 modes
#   3. svn:special properties + "link <target>" content vs git symlinks (120000)
#   4. file contents (all files at HEAD; a bounded sample per checked revision)
#
# Usage:
#   verify-git2svn.sh <git-repo> <svn-base-url> <map-file> [scope]
#
#   scope   all   = every revision in the map file (slow: full content check)
#           head  = only the latest revision (default)
#           N     = N randomly sampled revisions (tree+props, sampled contents)
#           0<f<1 = fraction of revisions sampled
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

# --- scratch dir: unique per run so concurrent verifications cannot collide ---
TMP=$(mktemp -d) || { echo "ERROR: cannot mktemp"; exit 2; }
trap 'rm -rf "$TMP"' EXIT
gtree="$TMP/gtree";  stree="$TMP/stree"
gexec="$TMP/gexec";  sexec="$TMP/sexec"
gspec="$TMP/gspec";  sspec="$TMP/sspec"
symlinks="$TMP/symlinks"
scat="$TMP/scat";    gcat="$TMP/gcat"

# --- select revisions ---
TOTAL=$(wc -l < "$MAP" | tr -d ' ')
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
        # sample exactly min(N, TOTAL) distinct revs: Fisher-Yates shuffle the
        # rev list, then take the first N (no shuf on macOS -> awk)
        REVS=$(awk -v n="$N" -v t="$TOTAL" '
            {a[NR]=$1}
            END{
                for(i=t;i>1;i--){j=int(rand()*i)+1; tmp=a[i]; a[i]=a[j]; a[j]=tmp}
                for(i=1;i<=n && i<=t;i++) print a[i]
            }' "$MAP")
        ;;
esac

fail=0
checked=0
for rev in $REVS; do
    sha=$(awk -v r="$rev" '$1==r{print $2; exit}' "$MAP")
    checked=$((checked+1))

    # 1. file names (whole lines compared, so spaces in paths survive)
    git ls-tree -r --name-only "$sha" | sort > "$gtree"
    svn ls -R "$SVN_BASE/trunk@$rev" 2>/dev/null | grep -v '/$' | sort > "$stree"
    if ! diff -q "$gtree" "$stree" >/dev/null; then
        echo "MISMATCH r$rev ($sha): file tree differs"
        diff "$gtree" "$stree" | head -20
        fail=1
    fi

    # 2. executable props (-F'\t' keeps paths with spaces intact)
    git ls-tree -r "$sha" | awk -F'\t' '$1 ~ /^100755 /{print $2}' | sort > "$gexec"
    svn propget -R svn:executable "$SVN_BASE/trunk@$rev" 2>/dev/null | sed "s#^$SVN_BASE/trunk/##; s/ - \*$//" | sort > "$sexec"
    if ! diff -q "$gexec" "$sexec" >/dev/null; then
        echo "MISMATCH r$rev ($sha): executable props differ"
        diff "$gexec" "$sexec" | head -20
        fail=1
    fi

    # 3. symlinks: svn:special must be set exactly on the 120000 paths
    git ls-tree -r "$sha" | awk -F'\t' '$1 ~ /^120000 /{print $2}' | sort > "$gspec"
    cp "$gspec" "$symlinks"
    svn propget -R svn:special "$SVN_BASE/trunk@$rev" 2>/dev/null | sed "s#^$SVN_BASE/trunk/##; s/ - \*$//" | sort > "$sspec"
    if ! diff -q "$gspec" "$sspec" >/dev/null; then
        echo "MISMATCH r$rev ($sha): svn:special (symlink) props differ"
        diff "$gspec" "$sspec" | head -20
        fail=1
    fi

    # 4. contents
    if [ "$SCOPE" = "head" ]; then
        files=$(cat "$gtree")
    else
        # sample up to 25 files per revision (same shuffle trick)
        files=$(awk '{a[NR]=$0}
                     END{for(i=NR;i>1;i--){j=int(rand()*i)+1; t=a[i]; a[i]=a[j]; a[j]=t}
                         for(i=1;i<=25 && i<=NR;i++) print a[i]}' "$gtree")
    fi
    while read -r f; do
        [ -n "$f" ] || continue
        svn cat "$SVN_BASE/trunk/$f@$rev" > "$scat" 2>/dev/null
        git -C "$GIT_REPO" show "$sha:$f" > "$gcat" 2>/dev/null
        if grep -qxF "$f" "$symlinks"; then
            # svn stores "link <target>"; git stores the bare target
            { printf 'link '; cat "$gcat"; } > "$gcat.2" && mv "$gcat.2" "$gcat"
        fi
        if ! cmp -s "$scat" "$gcat"; then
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
