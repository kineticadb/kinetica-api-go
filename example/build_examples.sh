#!/bin/bash

# Navigate to the directory where the script is located (the 'example' dir)
cd "$(dirname "$0")" || exit 1

# Define the target bin directory
BIN_DIR="bin"

# Determine build mode from the first argument (default to 'dev' if not provided)
MODE=${1:-dev}

echo "========================================"
echo " Build Mode: $MODE"
echo "========================================"

# Toggle go.mod replace directives based on the mode
if [ "$MODE" == "dev" ]; then
    echo "Setting up local development overrides..."
    # Add the replace directive to use the local parent directory
    go mod edit -replace github.com/kineticadb/kinetica-api-go/v7=../
    
elif [ "$MODE" == "release" ]; then
    echo "Setting up release mode (using official GitHub packages)..."
    # Remove the replace directive to force fetching from GitHub
    go mod edit -dropreplace github.com/kineticadb/kinetica-api-go/v7
    
    # Optionally: Pull the absolute latest remote version from GitHub
    # go get github.com/kineticadb/kinetica-api-go/v7@latest
else
    echo "Error: Unknown mode '$MODE'. Please use 'dev' or 'release'."
    exit 1
fi

# Synchronize dependencies before building
echo "Running go mod tidy..."
go mod tidy

# 1. Create the "bin" directory if it does not exist
if [ ! -d "$BIN_DIR" ]; then
    echo "Creating directory: $BIN_DIR"
    mkdir -p "$BIN_DIR"
fi

echo "Starting compilation..."

# 2. Traverse all subdirectories
for d in */; do
    # Remove the trailing slash from the directory name
    dir_name="${d%/}"

    # Skip the "bin" directory itself
    if [ "$dir_name" == "$BIN_DIR" ]; then
        continue
    fi

    # 3. Check if the subdirectory contains any .go files
    if ls "$dir_name"/*.go 1> /dev/null 2>&1; then
        echo "Building $dir_name..."
        
        # 4. Compile the Go program and output the binary into the bin folder
        go build -o "$BIN_DIR/$dir_name" "./$dir_name"
        
        if [ $? -eq 0 ]; then
            echo " -> Successfully built $BIN_DIR/$dir_name"
        else
            echo " -> Failed to build $dir_name"
        fi
    fi
done

echo "========================================"
echo "Build complete. Binaries are in $BIN_DIR/"
echo "========================================"
