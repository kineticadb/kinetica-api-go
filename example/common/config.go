// Package common provides common utilities for examples
package common

import (
	"os"

	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

// GetConnectionConfig loads Kinetica connection configuration from environment variables.
//
// Environment Variables:
//   - KINETICA_URL: Server URL (default: "http://localhost:9191")
//   - KINETICA_USERNAME: Username (default: "user")
//   - KINETICA_PASSWORD: Password (default: "password")
//
// Returns the URL and KineticaOptions configured with credentials.
func GetConnectionConfig() (string, *kinetica.KineticaOptions) {
	url := getEnv("KINETICA_URL", "http://localhost:9191")
	username := getEnv("KINETICA_USERNAME", "user")
	password := getEnv("KINETICA_PASSWORD", "password")

	options := &kinetica.KineticaOptions{
		Username:           username,
		Password:           password,
		ByPassSslCertCheck: true,
	}

	return url, options
}

func getEnv(key, fallback string) string {
	if value, exists := os.LookupEnv(key); exists {
		return value
	}
	return fallback
}
