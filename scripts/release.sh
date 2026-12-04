#!/bin/bash

# Release script for Ingot: bumps the version, builds binaries for every
# platform, then commits + tags the bump and publishes a GitHub release with
# the binaries attached. Releases are distributed via GitHub Releases
# directly (internal/updater checks the GitHub API) -- there's no separate
# manifest/cloud-storage upload step.
#
# Every step can be rerun: if a release stops partway (a failed image push,
# a tag that couldn't be signed), run the same command again from the same
# commit and it carries on, skipping what's already done.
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

REPO_ROOT="$(cd .. && pwd)"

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
if grep -qE "^[[:space:]]*Version = \"${VERSION//./\\.}\"" ../internal/config/config.go; then
    echo "Version is already ${VERSION}, so there's no bump to commit."
else
    echo "Updating version..."
    sed -i.bak -E "s/^([[:space:]]*)Version = \".*\"/\1Version = \"${VERSION}\"/" ../internal/config/config.go
    rm ../internal/config/config.go.bak

    git -C "$REPO_ROOT" add internal/config/config.go
    git -C "$REPO_ROOT" commit -m "Bump version to ${VERSION}"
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

if gh release view "v${VERSION}" --repo aliasproject/ingot >/dev/null 2>&1; then
    echo -e "${YELLOW}Release v${VERSION} already exists, so it's left as it is.${NC}"
    exit 0
fi

gh release create "v${VERSION}" \
    "$BUILD_DIR"/ingot-darwin-amd64 \
    "$BUILD_DIR"/ingot-darwin-arm64 \
    "$BUILD_DIR"/ingot-linux-amd64 \
    "$BUILD_DIR"/ingot-linux-arm64 \
    "$BUILD_DIR"/ingot-windows-amd64.exe \
    --repo aliasproject/ingot \
    --title "v${VERSION}" \
    --notes "$NOTES"

echo ""
echo -e "${GREEN}✓ Released v${VERSION}: https://github.com/aliasproject/ingot/releases/tag/v${VERSION}${NC}"
