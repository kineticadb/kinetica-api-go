#!/bin/bash

# Run all example binaries in sequence (except load_generator)
# Usage: ./run_examples.sh
#
# Environment variables (optional):
#   KINETICA_URL      - Server URL (default: http://localhost:9191)
#   KINETICA_USERNAME - Username (default: user)
#   KINETICA_PASSWORD - Password (default: password)

cd "$(dirname "$0")" || exit 1

BIN_DIR="bin"

# Default environment variables if not set
export KINETICA_URL="${KINETICA_URL:-http://localhost:9191}"
export KINETICA_USERNAME="${KINETICA_USERNAME:-user}"
export KINETICA_PASSWORD="${KINETICA_PASSWORD:-password}"

echo "========================================"
echo " Running Kinetica Go API Examples"
echo "========================================"
echo "Server: $KINETICA_URL"
echo "User:   $KINETICA_USERNAME"
echo "========================================"
echo ""

# Check if bin directory exists
if [ ! -d "$BIN_DIR" ]; then
    echo "Error: $BIN_DIR directory not found. Run ./build_examples.sh first."
    exit 1
fi

# Examples to skip (load_generator is long-running, common is not executable, orig_examples needs args)
SKIP_EXAMPLES="load_generator common orig_examples"

# Track results
PASSED=0
FAILED=0
SKIPPED=0

# Run each example
for binary in "$BIN_DIR"/*; do
    if [ -x "$binary" ] && [ -f "$binary" ]; then
        name=$(basename "$binary")

        # Check if this example should be skipped
        skip=false
        for skip_name in $SKIP_EXAMPLES; do
            if [ "$name" == "$skip_name" ]; then
                skip=true
                break
            fi
        done

        if [ "$skip" = true ]; then
            echo "⏭  Skipping $name"
            ((SKIPPED++))
            continue
        fi

        echo "========================================"
        echo "▶  Running: $name"
        echo "========================================"

        # Run with timeout
        timeout 60s "$binary"
        exit_code=$?

        if [ $exit_code -eq 0 ]; then
            echo "✓  $name completed successfully"
            ((PASSED++))
        elif [ $exit_code -eq 124 ]; then
            echo "✗  $name timed out (60s limit)"
            ((FAILED++))
        else
            echo "✗  $name failed with exit code $exit_code"
            ((FAILED++))
        fi
        echo ""
    fi
done

echo "========================================"
echo " Summary"
echo "========================================"
echo "  Passed:  $PASSED"
echo "  Failed:  $FAILED"
echo "  Skipped: $SKIPPED"
echo "========================================"

if [ $FAILED -gt 0 ]; then
    exit 1
fi
