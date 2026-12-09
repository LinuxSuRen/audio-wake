#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

KWS_NAME="sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20"
ASR_NAME="sherpa-onnx-paraformer-zh-small-2024-03-09"
TTS_NAME="vits-melo-tts-zh_en"
KWS_URL="https://github.com/k2-fsa/sherpa-onnx/releases/download/kws-models/${KWS_NAME}.tar.bz2"
ASR_URL="https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/${ASR_NAME}.tar.bz2"
TTS_URL="https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/${TTS_NAME}.tar.bz2"
SPEAKER_NAME="3dspeaker_speech_campplus_sv_zh-cn_16k-common.onnx"
SPEAKER_SHA256="e6af4d4c444f3dab01d991bb9b7d5af98eb979e329f6c8880a19d5553561ed25"
SPEAKER_URL="https://github.com/k2-fsa/sherpa-onnx/releases/download/speaker-recongition-models/${SPEAKER_NAME}"

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

mkdir -p models

fetch() {
  local url="$1"
  local name="$2"

  echo "下载 $name ..."
  curl -fL --retry 3 "$url" -o "$TMP_DIR/$name.tar.bz2"
  tar xjf "$TMP_DIR/$name.tar.bz2" -C "$TMP_DIR"
  rm -rf "models/$name"
  mv "$TMP_DIR/$name" "models/$name"
}

if [ ! -f "models/${KWS_NAME}/tokens.txt" ]; then
  fetch "$KWS_URL" "${KWS_NAME}"
else
  echo "已存在 models/${KWS_NAME}，跳过"
fi

if [ ! -f "models/paraformer-zh-small/tokens.txt" ]; then
  fetch "$ASR_URL" "${ASR_NAME}"
  rm -rf "models/paraformer-zh-small"
  mv "models/${ASR_NAME}" "models/paraformer-zh-small"
else
  echo "已存在 models/paraformer-zh-small，跳过"
fi

if [ ! -f "models/${TTS_NAME}/model.onnx" ]; then
  if [ -e "models/${TTS_NAME}" ]; then
    echo "models/${TTS_NAME} 已存在但模型不完整，请检查后重新下载" >&2
    exit 1
  fi
  fetch "$TTS_URL" "$TTS_NAME"
else
  echo "已存在 models/${TTS_NAME}，跳过"
fi

speaker_checksum() {
  if command -v sha256sum >/dev/null; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    echo "校验声纹模型需要 sha256sum 或 shasum" >&2
    return 1
  fi
}

if [ ! -f "models/$SPEAKER_NAME" ]; then
  echo "下载声纹模型 $SPEAKER_NAME ..."
  curl -fL --retry 3 "$SPEAKER_URL" -o "$TMP_DIR/$SPEAKER_NAME"
  if [ "$(speaker_checksum "$TMP_DIR/$SPEAKER_NAME")" != "$SPEAKER_SHA256" ]; then
    echo "声纹模型 SHA256 校验失败" >&2
    exit 1
  fi
  mv "$TMP_DIR/$SPEAKER_NAME" "models/$SPEAKER_NAME"
elif [ "$(speaker_checksum "models/$SPEAKER_NAME")" != "$SPEAKER_SHA256" ]; then
  echo "已有声纹模型校验失败，请检查 models/$SPEAKER_NAME 后重新下载" >&2
  exit 1
else
  echo "已存在且校验通过 models/$SPEAKER_NAME，跳过"
fi

if [ -x ./audio-wake ]; then
  echo "模型已准备好，可以运行：./audio-wake"
else
  echo "模型已准备好，可以运行：go run ."
fi
