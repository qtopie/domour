#!/bin/bash
# Domour llama.cpp Metal Interactive Chat Launcher

set -e

DIR="$(cd "$(dirname "$0")" && pwd)"
cd "$DIR"

MODELS_DIR="$HOME/.cosmos-star/data/llamacpp/models"
DEFAULT_MODEL="$MODELS_DIR/google_gemma-4-26B-A4B-it-Q4_K_M.gguf"

case "$1" in
    1|"gemma26b")
        MODEL="$MODELS_DIR/google_gemma-4-26B-A4B-it-Q4_K_M.gguf"
        shift
        ;;
    2|"gemma12b")
        MODEL="$MODELS_DIR/gemma-4-12B-it-Q5_K_M.gguf"
        shift
        ;;
    3|"qwen9b")
        MODEL="$MODELS_DIR/Qwen_Qwen3.5-9B-Q8_0.gguf"
        shift
        ;;
    "")
        MODEL="$DEFAULT_MODEL"
        ;;
    -*)
        MODEL="$DEFAULT_MODEL"
        ;;
    *)
        MODEL="$1"
        shift
        ;;
esac

echo "=========================================================="
echo "  Domour llama.cpp Metal GPU Interactive CLI"
echo "  Target Model: $(basename "$MODEL")"
echo "=========================================================="

exec ./bin/domour llamacpp chat --model "$MODEL" "$@"
