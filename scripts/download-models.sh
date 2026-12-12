#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

# 与程序保持一致：AUDIO_WAKE_HOME 优先，否则使用用户目录下的统一模型目录。
if [ -n "${MODELS_DIR:-}" ]; then
  :
elif [ -n "${AUDIO_WAKE_HOME:-}" ]; then
  MODELS_DIR="${AUDIO_WAKE_HOME%/}/models"
else
  MODELS_DIR="${HOME%/}/.audio-wake/models"
fi

KWS_NAME="sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20"
ASR_NAME="sherpa-onnx-paraformer-zh-small-2024-03-09"
ASR_DIR="paraformer-zh-small"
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

mkdir -p "$MODELS_DIR"
echo "模型目录：$MODELS_DIR"

fetch() {
  local url="$1"
  local name="$2"

  echo "下载 $name ..."
  curl -fL --retry 3 "$url" -o "$TMP_DIR/$name.tar.bz2"
  tar xjf "$TMP_DIR/$name.tar.bz2" -C "$TMP_DIR"
}

kws_complete() {
  local dir="$MODELS_DIR/$KWS_NAME"
  for file in \
    encoder-epoch-13-avg-2-chunk-16-left-64.int8.onnx \
    decoder-epoch-13-avg-2-chunk-16-left-64.onnx \
    joiner-epoch-13-avg-2-chunk-16-left-64.int8.onnx \
    tokens.txt; do
    [ -f "$dir/$file" ] || return 1
  done
}

asr_complete() {
  local dir="$MODELS_DIR/$ASR_DIR"
  [ -f "$dir/model.int8.onnx" ] && [ -f "$dir/tokens.txt" ]
}

tts_complete() {
  local dir="$MODELS_DIR/$TTS_NAME"
  for file in model.onnx tokens.txt lexicon.txt date.fst number.fst; do
    [ -f "$dir/$file" ] || return 1
  done
}

if kws_complete; then
  echo "已存在完整的唤醒模型，跳过"
else
  fetch "$KWS_URL" "$KWS_NAME"
  rm -rf "$MODELS_DIR/$KWS_NAME"
  mv "$TMP_DIR/$KWS_NAME" "$MODELS_DIR/$KWS_NAME"
fi

if asr_complete; then
  echo "已存在完整的识别模型，跳过"
else
  fetch "$ASR_URL" "$ASR_NAME"
  rm -rf "$MODELS_DIR/$ASR_DIR"
  mv "$TMP_DIR/$ASR_NAME" "$MODELS_DIR/$ASR_DIR"
fi

if tts_complete; then
  echo "已存在完整的语音合成模型，跳过"
else
  fetch "$TTS_URL" "$TTS_NAME"
  rm -rf "$MODELS_DIR/$TTS_NAME"
  mv "$TMP_DIR/$TTS_NAME" "$MODELS_DIR/$TTS_NAME"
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

if [ ! -f "$MODELS_DIR/$SPEAKER_NAME" ]; then
  echo "下载声纹模型 $SPEAKER_NAME ..."
  curl -fL --retry 3 "$SPEAKER_URL" -o "$TMP_DIR/$SPEAKER_NAME"
  if [ "$(speaker_checksum "$TMP_DIR/$SPEAKER_NAME")" != "$SPEAKER_SHA256" ]; then
    echo "声纹模型 SHA256 校验失败" >&2
    exit 1
  fi
  mv "$TMP_DIR/$SPEAKER_NAME" "$MODELS_DIR/$SPEAKER_NAME"
elif [ "$(speaker_checksum "$MODELS_DIR/$SPEAKER_NAME")" != "$SPEAKER_SHA256" ]; then
  echo "已有声纹模型校验失败，请检查 $MODELS_DIR/$SPEAKER_NAME 后重新下载" >&2
  exit 1
else
  echo "已存在且校验通过声纹模型，跳过"
fi

echo "模型已准备好，保存在 $MODELS_DIR"
if [ -x ./audio-wake ]; then
  echo "可以运行：./audio-wake"
else
  echo "可以运行：go run ."
fi
