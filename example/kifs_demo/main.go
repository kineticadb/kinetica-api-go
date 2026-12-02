// Package main demonstrates the KiFS (Kinetica File System) API.
//
// This example shows how to:
//   - Create directories
//   - Upload files, with a progress listener
//   - List files and directories
//   - Download files, with a progress listener
//   - Delete files and directories
//
// Usage:
//
//	KINETICA_URL="http://localhost:9191" go run main.go
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/kineticadb/kinetica-api-go/v7/example/common"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica/kifs"
)

func main() {
	ctx := context.Background()

	fmt.Println("=== KiFS File System API Demo ===")
	fmt.Println()

	// Get connection config from environment
	url, options := common.GetConnectionConfig()

	// Connect to Kinetica
	fmt.Println("Connecting to Kinetica...")
	db := kinetica.NewWithOptions(ctx, url, options)
	fmt.Println("Connected!")
	fmt.Println()

	// Create file handler
	handler := kifs.NewFileHandler(db)

	// Test directory name
	testDir := "go_kifs_demo_test"

	// 1. Create a directory
	fmt.Printf("1. Creating directory '%s'...\n", testDir)
	if err := handler.CreateDirectory(ctx, testDir, true); err != nil {
		log.Fatalf("Failed to create directory: %v", err)
	}
	fmt.Println("   Directory created!")
	fmt.Println()

	// 2. Check if directory exists
	fmt.Println("2. Checking if directory exists...")
	exists, _ := handler.KifsDirectoryExists(ctx, testDir)
	fmt.Printf("   Directory '%s' exists: %v\n\n", testDir, exists)

	// 3. Show all directories
	fmt.Println("3. Listing all KiFS directories...")
	dirs, err := handler.ShowAllDirectories(ctx)
	if err != nil {
		log.Fatalf("Failed to list directories: %v", err)
	}
	fmt.Printf("   Found %d directories:\n", len(dirs))
	for _, dir := range dirs {
		fmt.Printf("   - %s (created by: %s)\n", dir.KifsPath, dir.CreatedBy)
	}
	fmt.Println()

	// 4. Create a test file locally and upload it
	fmt.Println("4. Creating and uploading a test file...")
	testContent := "Hello from Go KiFS API!\nThis is a test file.\n"
	localTestFile := filepath.Join(os.TempDir(), "kifs_go_test.txt")
	if err := os.WriteFile(localTestFile, []byte(testContent), 0o644); err != nil {
		log.Fatalf("Failed to create local file: %v", err)
	}
	defer os.Remove(localTestFile)
	fmt.Printf("   Created local file: %s\n", localTestFile)

	// Upload with progress callbacks
	uploadListener := &kifs.UploadListenerFuncs{
		MultiPartUploadComplete: func([]*kifs.Result) {
			fmt.Println("   Multi-part upload complete!")
		},
		PartUpload: func(result *kifs.Result) {
			if info := result.UploadInfo; info != nil {
				fmt.Printf("   Uploaded part %d of %d\n", info.UploadPartNumber, info.TotalParts)
			}
		},
		FullFileUpload: func(result *kifs.Result) {
			if result.Successful {
				fmt.Printf("   Full file upload complete: %v\n", result.FullFileNames)
			} else {
				fmt.Printf("   Upload error: %s\n", result.ErrorMessage)
			}
		},
	}

	// A file given by name is uploaded alone, recursive or not
	uploadOptions := kifs.NewDefaultUploadOptions()
	if _, err := handler.UploadWithOptions(ctx, localTestFile, testDir, uploadOptions, uploadListener); err != nil {
		log.Fatalf("Failed to upload file: %v", err)
	}
	fmt.Println("   File uploaded!")
	fmt.Println()

	// 5. List files in the directory
	fmt.Printf("5. Listing files in '%s'...\n", testDir)
	files, err := handler.ShowFiles(ctx, []string{testDir})
	if err != nil {
		log.Fatalf("Failed to list files: %v", err)
	}
	fmt.Printf("   Found %d files:\n", len(files))
	for _, file := range files {
		fmt.Printf("   - %s (%d bytes, created by: %s)\n", file.FileName, file.FileSize, file.CreatedBy)
	}
	fmt.Println()

	// 6. Download the files
	fmt.Println("6. Downloading files...")
	downloadDir, err := os.MkdirTemp("", "kifs_download_test_*")
	if err != nil {
		log.Fatalf("Failed to create download directory: %v", err)
	}
	defer os.RemoveAll(downloadDir)

	downloadListener := &kifs.DownloadListenerFuncs{
		MultiPartDownloadComplete: func([]*kifs.Result) {
			fmt.Println("   Multi-part download complete!")
		},
		PartDownload: func(result *kifs.Result) {
			if info := result.DownloadInfo; info != nil {
				// Download parts are numbered from 0
				fmt.Printf("   Downloaded part %d of %d\n", info.DownloadPartNumber+1, info.TotalParts)
			}
		},
		FullFileDownload: func(fileNames []string) {
			fmt.Printf("   Full file download complete: %d files\n", len(fileNames))
		},
	}

	if _, err := handler.DownloadDirWithOptions(ctx, testDir, downloadDir, nil, downloadListener); err != nil {
		log.Fatalf("Failed to download directory: %v", err)
	}

	// Verify downloaded content
	downloadedFile := filepath.Join(downloadDir, "kifs_go_test.txt")
	if downloaded, err := os.ReadFile(downloadedFile); err == nil {
		fmt.Printf("   Downloaded file content matches: %v\n", string(downloaded) == testContent)
	}
	fmt.Println()

	// 7. Delete files in the directory
	fmt.Printf("7. Deleting files in '%s'...\n", testDir)
	if err := handler.DeleteFilesInDir(ctx, testDir, true); err != nil {
		log.Fatalf("Failed to delete files: %v", err)
	}
	fmt.Println("   Files deleted!")
	fmt.Println()

	// 8. Delete the directory
	fmt.Printf("8. Deleting directory '%s'...\n", testDir)
	if err := handler.DeleteDirectory(ctx, testDir, true, true); err != nil {
		log.Fatalf("Failed to delete directory: %v", err)
	}
	fmt.Println("   Directory deleted!")
	fmt.Println()

	// 9. Verify directory is gone
	fmt.Println("9. Verifying directory is deleted...")
	stillExists, _ := handler.KifsDirectoryExists(ctx, testDir)
	fmt.Printf("   Directory '%s' exists: %v\n\n", testDir, stillExists)

	fmt.Println("=== Demo Complete ===")
}
