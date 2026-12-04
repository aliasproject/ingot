#!/bin/bash

# Release script for Ingot: bumps the version, builds binaries for every
# platform, then commits + tags the bump and publishes a GitHub release with
# the binaries attached. Releases are distributed via GitHub Releases
# directly (internal/updater checks the GitHub API) -- there's no separate
# manifest/cloud-storage upload step.
#
# If a release stops partway (a failed image push, a tag that couldn't be
# signed, an upload that died), run the same command again from the same
# commit. It skips the version commit and the tag when they're already made,
# rebuilds and re-pushes the binaries and images (only a CLI built from the
# unreleased bump commit pulls those tags yet), and finishes a draft release.
# A version that's already published is refused before anything is rebuilt.
set -e

# Configuration
VERSION="${1:-}"

# Colors
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m'

# Check version argument
if [ -z "$VERSION" ]; then
    echo -e "${RED}Error: Version required${NC}"
    echo "Usage: $0 <version> [notes]"
    echo "Example: $0 1.0.0 'Bug fixes and improvements'"
    exit 1
fi

NOTES="${2:-Bug fixes and improvements}"
NOTES_GIVEN="${2:+yes}"

# Plain X.Y.Z only: the version goes into the config.go sed and grep below.
if ! [[ "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo -e "${RED}Error: version must look like 2.4.1${NC}"
    exit 1
fi

REPO_ROOT="$(cd .. && pwd)"
GH_REPO="aliasproject/ingot"

# release_state prints "published", "draft" or "none" for v$VERSION, and
# stops the script if GitHub can't be asked (auth, network): treating that
# as "none" would try to create a release that may already exist.
release_state() {
    local out
    if out=$(gh release view "v${VERSION}" --repo "$GH_REPO" --json isDraft -q .isDraft 2>&1); then
        if [ "$out" = "true" ]; then echo draft; else echo published; fi
    elif echo "$out" | grep -q "^release not found"; then
        echo none
    else
        echo -e "${RED}Error: couldn't check for an existing v${VERSION} release: ${out}${NC}" >&2
        exit 1
    fi
}

# A published release is live: rerunning would re-push the images users of
# that version already pull.
RELEASE_STATE=$(release_state)
if [ "$RELEASE_STATE" = "published" ]; then
    echo -e "${RED}Error: v${VERSION} is already released${NC}"
    exit 1
fi

# A dirty tree would otherwise get swept into the version-bump commit below.
if [ -n "$(git -C "$REPO_ROOT" status --porcelain)" ]; then
    echo -e "${RED}Error: working tree is not clean -- commit or stash first${NC}"
    exit 1
fi

echo -e "${GREEN}Building Ingot v${VERSION}${NC}"

# Update version in code. Anchored to a line starting with "Version" (after
# leading whitespace) specifically so it doesn't also match DefaultPHPVersion
# = "..." a few lines down - a previous unanchored pattern here did exactly
# that, silently overwriting the default PHP version with the release number.
# A rerun after a failed release finds the version already set and the
# bump already committed, so it skips the commit instead of stopping on
# "nothing to commit".
# Only the bump commit itself counts, so an unrelated commit that happens
# to set the version isn't tagged as the release.
if grep -qE "^[[:space:]]*Version = \"${VERSION//./\\.}\"" ../internal/config/config.go; then
    if [ "$(git -C "$REPO_ROOT" log -1 --format=%s)" != "Bump version to ${VERSION}" ]; then
        echo -e "${RED}Error: the version is already ${VERSION}, but HEAD isn't its bump commit${NC}"
        exit 1
    fi
    echo "Version is already ${VERSION}, so there's no bump to commit."
else
    echo "Updating version..."
    sed -i.bak -E "s/^([[:space:]]*)Version = \".*\"/\1Version = \"${VERSION}\"/" ../internal/config/config.go
    rm ../internal/config/config.go.bak

    git -C "$REPO_ROOT" add internal/config/config.go
    git -C "$REPO_ROOT" commit -m "Bump version to ${VERSION}"
fi

# A tag left on another commit (the bump was amended or rebased after a
# failed run, or another clone tagged it) stops the release here, before any
# image is pushed.
if git -C "$REPO_ROOT" rev-parse -q --verify "refs/tags/v${VERSION}" >/dev/null &&
    [ "$(git -C "$REPO_ROOT" rev-parse "v${VERSION}^{commit}")" != "$(git -C "$REPO_ROOT" rev-parse HEAD)" ]; then
    echo -e "${RED}Error: tag v${VERSION} already exists on another commit${NC}"
    exit 1
fi
REMOTE_TAG=$(git -C "$REPO_ROOT" ls-remote --tags origin "refs/tags/v${VERSION}^{}" | cut -f1)
if [ -n "$REMOTE_TAG" ] && [ "$REMOTE_TAG" != "$(git -C "$REPO_ROOT" rev-parse HEAD)" ]; then
    echo -e "${RED}Error: tag v${VERSION} on origin is on another commit${NC}"
    exit 1
fi

# Build directory
BUILD_DIR="./build"
rm -rf "$BUILD_DIR"
mkdir -p "$BUILD_DIR"

# Build for each platform
echo -e "${YELLOW}Building binaries...${NC}"

build_binary() {
    local GOOS=$1
    local GOARCH=$2
    local OUTPUT="ingot-${GOOS}-${GOARCH}"

    if [ "$GOOS" = "windows" ]; then
        OUTPUT="${OUTPUT}.exe"
    fi

    echo "  → ${GOOS}/${GOARCH}"

    GOOS=$GOOS GOARCH=$GOARCH go build \
        -ldflags="-s -w -X github.com/aliasproject/ingot/internal/config.Version=${VERSION}" \
        -o "$BUILD_DIR/$OUTPUT" \
        ../cmd/main.go

    local SIZE=$(stat -f%z "$BUILD_DIR/$OUTPUT" 2>/dev/null || stat -c%s "$BUILD_DIR/$OUTPUT")
    echo "    Size: $(echo $SIZE | awk '{printf "%.1fMB", $1/1024/1024}')"
}

# Build all platforms
build_binary "darwin" "amd64"
build_binary "darwin" "arm64"
build_binary "linux" "amd64"
build_binary "linux" "arm64"
build_binary "windows" "amd64"

echo -e "${GREEN}✓ Build complete!${NC}"

# The ingot_idle service image. The CLI runs the tag matching its own
# version (config.IdleImage), so it must be pushed before the release is
# published. Needs `docker buildx` and a ghcr.io login with write:packages.
echo -e "${YELLOW}Building and pushing ghcr.io/aliasproject/ingot-idle:${VERSION}...${NC}"
docker buildx build \
    --platform linux/amd64,linux/arm64 \
    -f "$REPO_ROOT/Dockerfile.idle" \
    -t "ghcr.io/aliasproject/ingot-idle:${VERSION}" \
    --push \
    "$REPO_ROOT"

# The certificate image (config.OpensslImage), versioned the same way.
echo -e "${YELLOW}Building and pushing ghcr.io/aliasproject/ingot-openssl:${VERSION}...${NC}"
docker buildx build \
    --platform linux/amd64,linux/arm64 \
    -f "$REPO_ROOT/Dockerfile.openssl" \
    -t "ghcr.io/aliasproject/ingot-openssl:${VERSION}" \
    --push \
    "$REPO_ROOT"
echo ""
echo "Files in $BUILD_DIR:"
ls -lh "$BUILD_DIR"

echo ""
echo -e "${YELLOW}Publishing to GitHub...${NC}"

git -C "$REPO_ROOT" push origin HEAD

# An annotated tag with a message, so it also works with tag.gpgsign set:
# a bare `git tag` then stops with "no tag message?". A tag left by an
# earlier run is reused, but only if it's on this commit.
if git -C "$REPO_ROOT" rev-parse -q --verify "refs/tags/v${VERSION}" >/dev/null; then
    if [ "$(git -C "$REPO_ROOT" rev-parse "v${VERSION}^{commit}")" != "$(git -C "$REPO_ROOT" rev-parse HEAD)" ]; then
        echo -e "${RED}Error: tag v${VERSION} already exists on another commit${NC}"
        exit 1
    fi
    echo "Tag v${VERSION} already exists on this commit."
else
    git -C "$REPO_ROOT" tag -m "v${VERSION}" "v${VERSION}"
fi
git -C "$REPO_ROOT" push origin "v${VERSION}"

ASSETS=(
    "$BUILD_DIR"/ingot-darwin-amd64
    "$BUILD_DIR"/ingot-darwin-arm64
    "$BUILD_DIR"/ingot-linux-amd64
    "$BUILD_DIR"/ingot-linux-arm64
    "$BUILD_DIR"/ingot-windows-amd64.exe
)

# gh release create uploads to a draft and publishes it last, so an upload
# that died leaves a draft: replace its assets and publish it.
RELEASE_STATE=$(release_state)
if [ "$RELEASE_STATE" = "draft" ]; then
    echo "Finishing the draft release v${VERSION}..."
    gh release upload "v${VERSION}" "${ASSETS[@]}" --repo "$GH_REPO" --clobber
    # Keep the draft's notes unless this run was given new ones.
    EDIT_NOTES=()
    if [ -n "$NOTES_GIVEN" ]; then EDIT_NOTES=(--notes "$NOTES"); fi
    gh release edit "v${VERSION}" --repo "$GH_REPO" --draft=false --title "v${VERSION}" "${EDIT_NOTES[@]}"
else
    gh release create "v${VERSION}" "${ASSETS[@]}" \
        --repo "$GH_REPO" \
        --title "v${VERSION}" \
        --notes "$NOTES"
fi

echo ""
echo -e "${GREEN}✓ Released v${VERSION}: https://github.com/${GH_REPO}/releases/tag/v${VERSION}${NC}"
