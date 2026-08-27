#!/usr/bin/env bash
# git2svn.sh — mirror every first-parent commit of a git branch into an SVN repository,
# one SVN revision per git commit (Redis master/trunk -> SVN trunk).
#
# Usage:
#   git2svn.sh <git-repo> <svn-repo-url> [branch] [worktree] [map-file] [log-file]
#
#   <git-repo>     path to a local git clone (must contain <branch>)
#   <svn-repo-url> file:// URL of an SVN repository that already contains /trunk
#   branch         default: unstable
#   worktree       default: /tmp/git2svn-wt  (git worktree used as file-content source)
#   map-file       default: <dir-of-repo>/git2svn-map.txt  (lines: <svn-rev>TAB<git-sha>)
#   log-file       default: <dir-of-repo>/git2svn.log
#
# Notes:
#   * SVN revisions are created with the current timestamp (svnmucc cannot set svn:date);
#     authors come from the git commit author.
#   * Git commits whose tree equals the parent tree produce no SVN revision (logged).
#   * Renames appear as delete+add (SVN has no rename in this simulated flow).
#   * Resumable: on restart, commits already recorded in map-file are skipped.
set -u

GIT_REPO="$1"; shift
SVN_BASE="$1"; shift
BRANCH="${1:-unstable}"; if [ $# -gt 0 ]; then shift; fi
WT="${1:-/tmp/git2svn-wt}"; if [ $# -gt 0 ]; then shift; fi
MAP="${1:-$(dirname "$GIT_REPO")/git2svn-map.txt}"; if [ $# -gt 0 ]; then shift; fi
LOG="${1:-$(dirname "$GIT_REPO")/git2svn.log}"

command -v svnmucc >/dev/null 2>&1 || { echo "ERROR: svnmucc not found"; exit 1; }

# --- make sure the standard layout exists ---
if ! svn ls "$SVN_BASE/trunk" >/dev/null 2>&1; then
    echo "== creating standard layout in $SVN_BASE (trunk/branches/tags)"
    svnmucc -U "$SVN_BASE" -m "create standard svn layout" --non-interactive mkdir /trunk mkdir /branches mkdir /tags || { echo "ERROR: cannot create layout"; exit 1; }
fi

cd "$GIT_REPO" || { echo "ERROR: cannot cd $GIT_REPO"; exit 1; }

# --- commit list: first-parent chain of the branch, oldest first ---
COMMITS=()
while IFS= read -r c; do COMMITS+=("$c"); done < <(git rev-list --reverse --first-parent "$BRANCH")
TOTAL=${#COMMITS[@]}
echo "== git2svn: repo=$GIT_REPO branch=$BRANCH commits=$TOTAL svn=$SVN_BASE trunk=$SVN_BASE/trunk"
[ "$TOTAL" -gt 0 ] || { echo "ERROR: no commits found"; exit 1; }

# --- git worktree used as the per-commit file source ---
if ! git worktree add --detach -q -f "$WT" "$(git rev-parse "$BRANCH")" 2>/dev/null; then
    git -C "$WT" checkout -q -f "$(git rev-parse "$BRANCH")" 2>/dev/null || { echo "ERROR: worktree unusable: $WT"; exit 1; }
fi

# --- resume point: last sha already converted ---
RESUME=""
if [ -s "$MAP" ]; then RESUME=$(tail -1 "$MAP" | cut -f2); fi

RAW=$(mktemp /tmp/g2s-raw.XXXXXX)
PDIR=$(mktemp /tmp/g2s-pdirs.XXXXXX)
NDIR=$(mktemp /tmp/g2s-ndirs.XXXXXX)
trap 'rm -f "$RAW" "$PDIR" "$NDIR"' EXIT

i=0
PREV=""
skipping=0
if [ -n "$RESUME" ]; then skipping=1; echo "== resuming after $RESUME ($(git rev-parse --short "$RESUME"))"; fi

for sha in "${COMMITS[@]}"; do
    i=$((i+1))
    if [ "$skipping" = 1 ]; then
        if [ "$sha" = "$RESUME" ]; then skipping=0; PREV="$sha"; fi
        continue
    fi

    short=$(git rev-parse --short "$sha")
    subject=$(git log -1 --format=%s "$sha")
    echo "[$i/$TOTAL] $short $subject"

    git -C "$WT" checkout -q -f "$sha" || { echo "  FATAL: checkout $short failed"; exit 1; }

    # raw diff vs previous first-parent commit.  Use the explicit two-commit form:
    # `git diff-tree <merge>` (single-arg) shows NOTHING for merge commits, so
    # single-arg diffs would silently drop everything a merge introduced.
    if [ -n "$PREV" ]; then
        git diff-tree -r --no-commit-id --no-renames "$PREV" "$sha" > "$RAW" || { echo "  FATAL: diff-tree failed"; exit 1; }
    else
        # root commit: --root lists its whole tree as additions
        git diff-tree -r --root --no-commit-id --no-renames "$sha" > "$RAW" || { echo "  FATAL: diff-tree failed"; exit 1; }
    fi

    # existing directories in the repo state (= PREV tree)
    if [ -n "$PREV" ]; then
        git ls-tree -r --name-only "$PREV" | awk '{ d=$0; sub(/[^\/]*$/,"",d); sub(/\/$/,"",d); if (d=="") d="."; print d }' | sort -u > "$PDIR"
    else
        echo "." > "$PDIR"
    fi

    # directories that must be created for added files
    : > "$NDIR"
    while read -r p; do
        d=${p%/*}; [ "$d" = "$p" ] && d="."
        while [ "$d" != "." ]; do
            if grep -qxF "$d" "$PDIR"; then break; fi
            printf '%s\n' "$d" >> "$NDIR"
            nd=${d%/*}; [ "$nd" = "$d" ] && d="." || d="$nd"
        done
    done < <(awk -F'\t' '{ split($1,a," "); if (substr(a[5],1,1)=="A") print $2 }' "$RAW")

    # --- assemble svnmucc actions, phase-ordered: rm first, then mkdir, then put/props ---
    OPS=()
    # phase 1: deletions
    while IFS=$'\t' read -r meta path; do
        [ -n "$meta" ] || continue
        set -- $meta
        st=${5%%[0-9]*}
        if [ "$st" = "D" ]; then OPS+=("rm" "/$path"); fi
    done < "$RAW"
    # phase 2: new directories
    if [ -s "$NDIR" ]; then
        while read -r d; do OPS+=("mkdir" "/$d"); done < <(sort -u "$NDIR" | awk '{ print gsub(/\//,"/") "\t" $0 }' | sort -n | cut -f2-)
    fi
    # phase 3: adds / mods / prop changes
    while IFS=$'\t' read -r meta path; do
        [ -n "$meta" ] || continue
        set -- $meta
        om=${1#:}; nm=$2; st=${5%%[0-9]*}
        case "$st" in
            A) OPS+=("put" "$WT/$path" "/$path")
               if [ "$nm" = "100755" ]; then OPS+=("propset" "svn:executable" "*" "/$path"); fi ;;
            M|T) OPS+=("put" "$WT/$path" "/$path")
               if [ "$om" != "$nm" ]; then
                   if [ "$nm" = "100755" ]; then OPS+=("propset" "svn:executable" "*" "/$path")
                   else OPS+=("propdel" "svn:executable" "/$path"); fi
               fi ;;
        esac
    done < "$RAW"

    if [ ${#OPS[@]} -eq 0 ]; then
        echo "  (empty tree change - no svn revision)"
        PREV="$sha"
        continue
    fi

    msg=$(git log -1 --format=%B "$sha")
    author=$(git log -1 --format=%an "$sha")
    [ -n "$author" ] || author=unknown

    # --- commit, retrying when a path "already exists" (git forgets empty dirs,
    # so a re-added directory may collide with a leftover empty dir in SVN) ---
    attempt=0
    while :; do
        attempt=$((attempt+1))
        out=$(svnmucc -U "$SVN_BASE/trunk" -m "$msg" -u "$author" --non-interactive "${OPS[@]}" 2>&1)
        rc=$?
        if [ "$rc" -eq 0 ]; then break; fi
        if [ "$attempt" -gt 30 ]; then
            echo "  FATAL: svnmucc failed (rc=$rc) at commit $short; last ok=$PREV" >&2
            echo "$out" >&2
            exit 1
        fi
        errpath=$(printf '%s\n' "$out" | sed -n "s/.*E160020: Path '\([^']*\)' already exists.*/\1/p" | head -1)
        if [ -z "$errpath" ]; then
            echo "  FATAL: svnmucc failed (rc=$rc) at commit $short; last ok=$PREV" >&2
            echo "$out" >&2
            exit 1
        fi
        case "$errpath" in
            /trunk/*) errpath="/${errpath#/trunk/}" ;;
            /*) : ;;
            *) errpath="/$errpath" ;;
        esac
        # drop a redundant mkdir, or insert rm before a put that hits an empty dir
        rebuild=(); j=0; found=0
        while [ $j -lt ${#OPS[@]} ]; do
            if [ "${OPS[$j]}" = "mkdir" ] && [ "${OPS[$((j+1))]:-}" = "$errpath" ]; then
                j=$((j+2)); found=1; continue
            fi
            rebuild+=("${OPS[$j]}"); j=$((j+1))
        done
        if [ "$found" = 0 ]; then
            rebuild=(); j=0
            while [ $j -lt ${#OPS[@]} ]; do
                if [ "${OPS[$j]}" = "put" ] && [ "${OPS[$((j+2))]:-}" = "$errpath" ]; then
                    rebuild+=("rm" "$errpath" "${OPS[$j]}" "${OPS[$((j+1))]}" "${OPS[$((j+2))]}")
                    j=$((j+3)); found=2; continue
                fi
                rebuild+=("${OPS[$j]}"); j=$((j+1))
            done
        fi
        if [ "$found" = 0 ]; then
            echo "  FATAL: E160020 for unexpected path '$errpath' at $short" >&2
            echo "$out" >&2
            exit 1
        fi
        OPS=("${rebuild[@]}")
        echo "  retry($attempt): resolved existing path $errpath"
    done
    rev=$(printf '%s\n' "$out" | sed -n 's/^r\([0-9][0-9]*\).*/\1/p')
    if [ -z "$rev" ]; then
        echo "  FATAL: cannot parse revision from output: $out" >&2
        exit 1
    fi
    printf '%s\t%s\n' "$rev" "$sha" >> "$MAP"
    echo "  -> r$rev"
    PREV="$sha"
done

echo "== done: $(wc -l < "$MAP") revisions converted"
