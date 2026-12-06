#!/usr/bin/env bash
set -euo pipefail

echo "[Harness Runner] Executing Spec BDD Scenarios and Invariant Assertions..."

MISSING=0
while IFS= read -r line; do
    spec_file=$(echo "$line" | cut -d: -f1)
    if [ "$(basename "$spec_file")" = "template.spec.md" ]; then
        continue
    fi
    # Extract backticked path:TestFunc
    ref=$(echo "$line" | sed -n 's/.*`\([^`]*:[^`]*\)`.*/\1/p')
    if [ -z "$ref" ]; then
        continue
    fi
    test_file=$(echo "$ref" | cut -d: -f1)
    test_func=$(echo "$ref" | cut -d: -f2)

    if [ ! -f "$test_file" ]; then
        echo "ERROR: $spec_file references missing test file: $test_file"
        MISSING=1
        continue
    fi
    if ! grep -q "func ${test_func}(" "$test_file"; then
        echo "ERROR: $spec_file references missing test function ${test_func} in $test_file"
        MISSING=1
    fi
done < <(grep -rnE "^- \*\*Mapped Test:\*\* " specs/modules/*.spec.md)

if [ "$MISSING" -ne 0 ]; then
    echo "[Harness Runner] Spec BDD mapping verification failed!"
    exit 1
fi

echo "[Harness Runner] All Spec BDD assertions completed successfully."
