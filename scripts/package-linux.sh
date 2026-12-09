#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

if [ "$(go env GOOS)" != linux ] || [ "$(uname -s)" != Linux ]; then
  echo "This script requires a native Linux build environment." >&2
  exit 1
fi

arch="$(go env GOARCH)"
case "$arch" in
  amd64)
    onnx_arch=x64
    onnx_sha256=c4f8994d56191d9d2c92a961b39fe790459f2c5d155f912b239506ea31359534
    ;;
  arm64)
    onnx_arch=aarch64
    onnx_sha256=28083273643f40fa6477ef9d53986fe216304710c4b1c743b217a4effd016339
    ;;
  *)
    echo "Unsupported architecture: $arch" >&2
    exit 1
    ;;
esac

for tool in patchelf ldd dpkg-query tar curl unzip sha256sum npm; do
  if ! command -v "$tool" >/dev/null; then
    echo "Missing required packaging tool: $tool" >&2
    exit 1
  fi
done

name="audio-wake-linux-${arch}"
bundle="dist/$name"
if [ -e "$bundle" ]; then
  echo "$bundle already exists; choose a fresh build directory." >&2
  exit 1
fi
npm run build --prefix frontend
mkdir -p "$bundle/lib" "$bundle/licenses" "$bundle/scripts" "$bundle/assets"
CGO_ENABLED=1 go build -trimpath -o "$bundle/audio-wake" .
sherpa_dir="$(go list -m -f '{{.Dir}}' github.com/k2-fsa/sherpa-onnx-go-linux)"
ldd "$bundle/audio-wake" > "$bundle/licenses/linked-libraries.txt"
if grep -q 'not found' "$bundle/licenses/linked-libraries.txt"; then
  cat "$bundle/licenses/linked-libraries.txt" >&2
  exit 1
fi

# glibc and its loader must come from the target OS, not the bundle.
while read -r soname source; do
  case "$soname" in
    libc.so.*|libm.so.*|libdl.so.*|libpthread.so.*|librt.so.*|libresolv.so.*|libutil.so.*)
      continue
      ;;
  esac
  cp -L "$source" "$bundle/lib/$soname"
  patchelf --set-rpath '$ORIGIN' "$bundle/lib/$soname"

  # Include Debian copyright and exact package versions for bundled system libraries.
  resolved="$(readlink -f "$source")"
  case "$resolved" in
    "$sherpa_dir"/*) continue ;;
  esac
  owner="$(dpkg-query -S "$source" "$resolved" 2>/dev/null | sed -n '1s/: \/.*//p' || true)"
  if [ -z "$owner" ]; then
    echo "Cannot identify the Debian package for $source; refusing to omit its license." >&2
    exit 1
  fi
  package="${owner%%:*}"
  mkdir -p "$bundle/licenses/$package"
  cp "/usr/share/doc/$package/copyright" "$bundle/licenses/$package/"
  dpkg-query -W -f='${binary:Package} ${Version}\n' "$owner" >> "$bundle/licenses/debian-packages.txt"
done < <(awk '$2 == "=>" && $3 ~ /^\// {print $1, $3}' "$bundle/licenses/linked-libraries.txt")

patchelf --set-rpath '$ORIGIN/lib' "$bundle/audio-wake"
go version -m "$bundle/audio-wake" > "$bundle/licenses/go-build.txt"
go list -m -f '{{.Path}} {{.Dir}}' all | while read -r module dir; do
  if [ -z "$dir" ]; then
    continue
  fi
  for license in "$dir"/LICENSE* "$dir"/COPYING* "$dir"/NOTICE*; do
    if [ -f "$license" ]; then
      mkdir -p "$bundle/licenses/go/$module"
      cp "$license" "$bundle/licenses/go/$module/"
    fi
  done
done
for package in vue @vue/runtime-core @vue/runtime-dom @vue/reactivity @vue/shared; do
  mkdir -p "$bundle/licenses/npm/$package"
  cp "frontend/node_modules/$package/LICENSE" "$bundle/licenses/npm/$package/LICENSE"
done

# sherpa-onnx v1.13.8 bundles ONNX Runtime 1.28.2 (see its cmake/onnxruntime-linux-*.cmake).
onnx_distribution="onnxruntime-linux-$onnx_arch-glibc2_17-Release-1.28.2"
notice_archive="$(mktemp)"
trap 'rm -f "$notice_archive"' EXIT
curl -fL --retry 3 \
  "https://github.com/csukuangfj/onnxruntime-libs/releases/download/v1.28.2/$onnx_distribution.zip" \
  -o "$notice_archive"
echo "$onnx_sha256  $notice_archive" | sha256sum --check
mkdir -p "$bundle/licenses/onnxruntime"
for notice in LICENSE ThirdPartyNotices.txt; do
  unzip -p "$notice_archive" "$onnx_distribution/$notice" > "$bundle/licenses/onnxruntime/$notice"
done

cp README.md LICENSE NOTICE settings.example.json keywords.txt "$bundle/"
cp assets/received.s16 "$bundle/assets/"
cp scripts/download-models.sh "$bundle/scripts/"
chmod +x "$bundle/scripts/download-models.sh"
tar czf "dist/$name.tar.gz" -C dist "$name"
echo "Created dist/$name.tar.gz"
