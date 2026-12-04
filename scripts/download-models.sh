#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

KWS_NAME="sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20"
ASR_NAME="sherpa-onnx-paraformer-zh-small-2024-03-09"
TTS_NAME="vits-melo-tts-zh_en"
KWS_URL="https://github.com/k2-fsa/sherpa-onnx/releases/download/kws-models/${KWS_NAME}.tar.bz2"
ASR_URL="https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/${ASR_NAME}.tar.bz2"
TTS_URL="https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/${TTS_NAME}.tar.bz2"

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

if [ -x ./audio-wake ]; then
  echo "模型已准备好，可以运行：./audio-wake"
else
  echo "模型已准备好，可以运行：go run ."
fi
