package workflow

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/orpheus-agents/orpheus-gitlab-mr-review/internal/orpheus"
)

const (
	helperRoot        = ".orpheus/gitlab-review/code"
	beforeRunTemplate = `#!/bin/sh
set -eu
umask 077

for command_name in git python3 base64 gzip sha256sum; do
  command -v "$command_name" >/dev/null 2>&1 || {
    echo "before_run: required command is unavailable: $command_name" >&2
    exit 1
  }
done

partial_clone=%t
git_transfer_once() {
  python3 -I - "$partial_clone" "$attempt" "$@" <<'ORPHEUS_GIT_TRANSFER'
%s
ORPHEUS_GIT_TRANSFER
}

can_retry_transfer() {
  [ "$1" != clone ] || python3 -I -c 'import os, sys; sys.exit(bool(os.listdir(".")))'
}

# Keep the retry loop in the hook process so stopping the hook stops retries.
git_transfer() {
  for attempt in 1 2 3; do
    git_transfer_once "$@" && return 0
    failure=$?
    case "$failure" in
      10|11|15|16|17) ;;
      *) return "$failure" ;;
    esac
    case "$attempt" in
      1) delay=2 ;;
      2) delay=5 ;;
      3)
        echo "before_run: exhausted git $1 3/3" >&2
        return "$failure"
        ;;
    esac
    can_retry_transfer "$1" || return "$failure"
    echo "before_run: retry git $1 $((attempt + 1))/3 in ${delay}s" >&2
    # A surviving sleep must not hold the hook runner's capture pipe open.
    sleep "$delay" >/dev/null 2>&1 || return "$failure"
    can_retry_transfer "$1" || return "$failure"
  done
}

# A linked worktree has a .git file pointing at its Git directory.
reused=false
if [ -d .git ] || { [ "$partial_clone" = true ] && [ -f .git ]; }; then
  reused=true
  origin=$(git remote get-url origin) || exit 1
  test "$origin" = "$ORPHEUS_GITLAB_PROJECT_CLONE_URL" || {
    echo "before_run: existing checkout origin does not match contract" >&2
    exit 1
  }
elif [ "$partial_clone" = true ]; then
  git_transfer clone --filter=blob:none --no-checkout -- "$ORPHEUS_GITLAB_PROJECT_CLONE_URL" . 1>&2
else
  git_transfer clone --no-checkout -- "$ORPHEUS_GITLAB_PROJECT_CLONE_URL" . 1>&2
fi

git_transfer fetch --no-tags origin 1>&2
git_transfer fetch --no-tags origin "+refs/merge-requests/$ORPHEUS_GITLAB_MR_IID/head:refs/remotes/origin/orpheus-mr-$ORPHEUS_GITLAB_MR_IID" 1>&2
head_sha=$(git rev-parse "refs/remotes/origin/orpheus-mr-$ORPHEUS_GITLAB_MR_IID^{commit}") || exit 1
test "$head_sha" = "$ORPHEUS_GITLAB_DIFF_HEAD_SHA" || {
  echo "before_run: merge request ref does not match pinned head SHA" >&2
  exit 14
}

git cat-file -e "$ORPHEUS_GITLAB_DIFF_BASE_SHA^{commit}" || exit 1
git cat-file -e "$ORPHEUS_GITLAB_DIFF_HEAD_SHA^{commit}" || exit 1
if [ "$partial_clone" = true ]; then
  # Switching HEAD can hide staged changes that match the incoming commit.
  require_clean_checkout() {
    changes=$(git status --porcelain --untracked-files=no 2>/dev/null) || exit 1
    test -z "$changes" || {
      echo "before_run: existing checkout has tracked changes" >&2
      exit 1
    }
  }
  if [ "$reused" = true ]; then
    index_path=$(git rev-parse --git-path index) || exit 1
    # A previous clone --no-checkout may not have created an index yet.
    if [ -f "$index_path" ]; then require_clean_checkout; fi
  fi
  git_transfer checkout --detach "$ORPHEUS_GITLAB_DIFF_HEAD_SHA"
  # A reused repository can hide tracked files even after a successful checkout.
  sparse=$(git config --bool --default=false core.sparseCheckout) || exit 1
  if [ "$sparse" = true ]; then
    git_transfer sparse-checkout disable
  fi
  if [ "$reused" = true ]; then
    require_clean_checkout
    # Status ignores manually hidden paths even with sparse checkout disabled.
    if ! python3 -I - 2>/dev/null <<'ORPHEUS_CHECK_INDEX'
import subprocess
import sys

entries = subprocess.check_output(["git", "ls-files", "-v", "-z"]).split(b"\0")
sys.exit(any(entry.startswith(b"S ") or entry[:1].islower() for entry in entries))
ORPHEUS_CHECK_INDEX
    then
      echo "before_run: existing checkout has hidden tracked paths" >&2
      exit 1
    fi
  fi
  git_transfer diff --no-ext-diff --no-textconv --binary --full-index --end-of-options "$ORPHEUS_GITLAB_DIFF_BASE_SHA...$ORPHEUS_GITLAB_DIFF_HEAD_SHA" --
else
  git checkout --detach "$ORPHEUS_GITLAB_DIFF_HEAD_SHA" 1>&2 || exit 1
fi

helper_path='%s'
helper_dir=${helper_path%%/review-pack}
mkdir -p "$helper_dir" "$ORPHEUS_GITLAB_REVIEW_DIR/findings" "$ORPHEUS_GITLAB_REVIEW_DIR/blocked" "$ORPHEUS_GITLAB_REVIEW_DIR/confirmed" "$ORPHEUS_GITLAB_REVIEW_DIR/rejected" "$ORPHEUS_GITLAB_REVIEW_DIR/recommendations" "$ORPHEUS_GITLAB_REVIEW_DIR/resolutions" "$ORPHEUS_GITLAB_REVIEW_DIR/tmp" || exit 1
if [ ! -f "$helper_path" ]; then
  helper_tmp="$helper_path.tmp.$$"
  trap 'rm -f "$helper_tmp"' EXIT HUP INT TERM
  printf '%%s' '%s' | base64 -d | gzip -d >"$helper_tmp" || exit 1
  test "$(sha256sum "$helper_tmp" | cut -d ' ' -f 1)" = '%s' || {
    echo "before_run: installed helper digest mismatch" >&2
    exit 1
  }
  chmod 0500 "$helper_tmp" || exit 1
  mv "$helper_tmp" "$helper_path" || exit 1
  trap - EXIT HUP INT TERM
fi
test "$(sha256sum "$helper_path" | cut -d ' ' -f 1)" = '%s' || {
  echo "before_run: helper digest mismatch" >&2
  exit 1
}

contract_tmp="$ORPHEUS_GITLAB_REVIEW_DIR/contract.json.tmp.$$"
trap 'rm -f "$contract_tmp"' EXIT HUP INT TERM
printf '%%s' '%s' | base64 -d >"$contract_tmp" || exit 1
mv "$contract_tmp" "$ORPHEUS_GITLAB_REVIEW_DIR/contract.json" || exit 1
trap - EXIT HUP INT TERM
`
	afterRunTemplate = `#!/bin/sh
set -eu
helper_path='%s'
test -f "$helper_path" || {
  echo "after_run: review helper is missing" >&2
  exit 1
}
test "$(sha256sum "$helper_path" | cut -d ' ' -f 1)" = '%s' || {
  echo "after_run: review helper digest mismatch" >&2
  exit 1
}
exec python3 -I "$helper_path" "$ORPHEUS_GITLAB_REVIEW_DIR"
`
)

type renderedHooks struct {
	Hooks        orpheus.HooksInput
	Environment  map[string]string
	HelperSHA256 string
}

func renderHooks(metadata MetadataV1, cloneURL string, mergeRequestIID int64, options Options) (renderedHooks, error) {
	contractJSON, err := json.Marshal(metadata)
	if err != nil {
		return renderedHooks{}, fmt.Errorf("encode hook contract: %w", err)
	}
	helperDigest := sha256.Sum256([]byte(helperAsset))
	helperHex := hex.EncodeToString(helperDigest[:])
	helperSHA256 := "sha256:" + helperHex
	if metadata.Protocol.HelperSHA256 != helperSHA256 {
		return renderedHooks{}, fmt.Errorf("render hooks: helper digest does not match metadata")
	}
	helperPayload, err := compressedBase64(helperAsset)
	if err != nil {
		return renderedHooks{}, fmt.Errorf("compress review helper: %w", err)
	}

	helperPath := helperRoot + "/" + helperHex + "/review-pack"
	beforeRun := fmt.Sprintf(
		beforeRunTemplate,
		options.GitCloneFilter == blobNone,
		gitTransfer,
		helperPath,
		helperPayload,
		helperHex,
		helperHex,
		base64.StdEncoding.EncodeToString(contractJSON),
	)
	afterRun := fmt.Sprintf(afterRunTemplate, helperPath, helperHex)

	return renderedHooks{
		Hooks: orpheus.HooksInput{
			BeforeRun:      new(beforeRun),
			AfterRun:       new(afterRun),
			TimeoutSeconds: new(options.HookTimeoutSeconds),
		},
		Environment: map[string]string{
			"ORPHEUS_GITLAB_PROJECT_CLONE_URL": cloneURL,
			"ORPHEUS_GITLAB_MR_IID":            fmt.Sprintf("%d", mergeRequestIID),
			"ORPHEUS_GITLAB_DIFF_BASE_SHA":     metadata.DiffRefs.BaseSHA,
			"ORPHEUS_GITLAB_DIFF_START_SHA":    metadata.DiffRefs.StartSHA,
			"ORPHEUS_GITLAB_DIFF_HEAD_SHA":     metadata.DiffRefs.HeadSHA,
			"ORPHEUS_GITLAB_REVIEW_DIR":        metadata.Review.ArtifactsPath,
		},
		HelperSHA256: helperSHA256,
	}, nil
}

func helperDigest() string {
	digest := sha256.Sum256([]byte(helperAsset))
	return "sha256:" + hex.EncodeToString(digest[:])
}

func compressedBase64(value string) (string, error) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write([]byte(value)); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}

	return base64.StdEncoding.EncodeToString(compressed.Bytes()), nil
}
