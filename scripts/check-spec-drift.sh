#!/usr/bin/env bash
set -euo pipefail

echo "[check-spec-drift.sh] Verifying code alignment with specs..."

DRIFT=0
for spec in specs/modules/*.spec.md; do
    [ -e "$spec" ] || continue
    base=$(basename "$spec")
    if [ "$base" = "template.spec.md" ]; then
        continue
    fi

    if ! grep -q "Mapped Test:" "$spec"; then
        echo "ERROR: $spec has no 'Mapped Test:' entries."
        DRIFT=1
    fi

    if grep -qE "^\- \*\*Status:\*\* Draft" "$spec"; then
        echo "ERROR: $spec is still marked as Draft."
        DRIFT=1
    fi
done

if [ "$DRIFT" -ne 0 ]; then
    echo "[check-spec-drift.sh] Spec drift detected!"
    exit 1
fi

echo "[check-spec-drift.sh] No spec drift detected."
