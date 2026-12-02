package kinetica

import (
	"fmt"
	"strconv"
	"strings"
)

// APIVersion is this client's version, kept equal to the VERSION file at the
// root of the repository, and reported in the X-Kinetica-Client header and
// by GetAPIVersion.
const APIVersion = "7.2.3"

// KineticaVersion is the version of a Kinetica server.
//
// Equal compares the four version components only, while CompareTo and the
// Is* comparisons also compare the build. Note that == on two
// KineticaVersion values compares the build too, unlike Equal.
type KineticaVersion struct {
	major      int32
	minor      int32
	revision   int32
	abiVersion int32
	build      int64
}

// NewKineticaVersion returns a version with a build of 0.
func NewKineticaVersion(major, minor, revision, abiVersion int32) KineticaVersion {
	return NewKineticaVersionWithBuild(major, minor, revision, abiVersion, 0)
}

// NewKineticaVersionWithBuild returns a version with the given build.
func NewKineticaVersionWithBuild(major, minor, revision, abiVersion int32, build int64) KineticaVersion {
	return KineticaVersion{major: major, minor: minor, revision: revision, abiVersion: abiVersion, build: build}
}

// Major returns the major version.
func (v KineticaVersion) Major() int32 { return v.major }

// Minor returns the minor version.
func (v KineticaVersion) Minor() int32 { return v.minor }

// Revision returns the revision.
func (v KineticaVersion) Revision() int32 { return v.revision }

// AbiVersion returns the ABI version.
func (v KineticaVersion) AbiVersion() int32 { return v.abiVersion }

// Build returns the build number.
func (v KineticaVersion) Build() int64 { return v.build }

// Version returns "major.minor.revision.abiVersion".
func (v KineticaVersion) Version() string {
	return fmt.Sprintf("%d.%d.%d.%d", v.major, v.minor, v.revision, v.abiVersion)
}

// FullVersion returns the version followed by the build.
func (v KineticaVersion) FullVersion() string {
	return fmt.Sprintf("%s.%d", v.Version(), v.build)
}

// String returns the version without the build.
func (v KineticaVersion) String() string {
	return v.Version()
}

// Equal reports whether the four version components are the same, ignoring
// the build.
func (v KineticaVersion) Equal(other KineticaVersion) bool {
	return v.major == other.major && v.minor == other.minor &&
		v.revision == other.revision && v.abiVersion == other.abiVersion
}

// CompareTo compares every component, the build included, returning -1, 0
// or 1.
func (v KineticaVersion) CompareTo(other KineticaVersion) int {
	a := [...]int64{int64(v.major), int64(v.minor), int64(v.revision), int64(v.abiVersion), v.build}
	b := [...]int64{int64(other.major), int64(other.minor), int64(other.revision), int64(other.abiVersion), other.build}
	for i := range a {
		switch {
		case a[i] < b[i]:
			return -1
		case a[i] > b[i]:
			return 1
		}
	}
	return 0
}

// IsNewerThan reports whether v comes after other, the build included.
func (v KineticaVersion) IsNewerThan(other KineticaVersion) bool { return v.CompareTo(other) > 0 }

// IsOlderThan reports whether v comes before other, the build included.
func (v KineticaVersion) IsOlderThan(other KineticaVersion) bool { return v.CompareTo(other) < 0 }

// IsEqualTo reports whether every component, the build included, is the
// same; unlike Equal.
func (v KineticaVersion) IsEqualTo(other KineticaVersion) bool { return v.CompareTo(other) == 0 }

// databaseServerVersionKey is the system property that holds the server's
// version.
const databaseServerVersionKey = "version.gpudb_core_version"

// parseServerVersion reads the server version from /show/system/properties:
// A.B.C.D.build, split on the first four periods, each of the first four an
// int32 and the rest an int64. The build is optional, and 0 when absent. A
// missing or malformed version is a KindAPI error.
func parseServerVersion(systemProperties map[string]string) (KineticaVersion, error) {
	version, ok := systemProperties[databaseServerVersionKey]
	if !ok {
		return KineticaVersion{}, NewError(KindAPI, fmt.Sprintf(
			"System properties does not have any entry for the '%s' key", databaseServerVersionKey))
	}

	parsed, err := parseVersionComponents(version)
	if err != nil {
		return KineticaVersion{}, NewError(KindAPI, "Could not parse server version; error: "+err.Error())
	}
	return parsed, nil
}

// parseVersionComponents parses A.B.C.D.build, or A.B.C.D with a build of 0.
func parseVersionComponents(version string) (KineticaVersion, error) {
	components := strings.SplitN(version, ".", 5)
	if len(components) < 4 {
		return KineticaVersion{}, fmt.Errorf(
			"Server version string in /show/system/properties response malformed "+
				"(expected at least four components): %s", version)
	}
	var parts [4]int32
	for i := 0; i < 4; i++ {
		value, err := strconv.ParseInt(components[i], 10, 32)
		if err != nil {
			return KineticaVersion{}, notANumberError(components[i])
		}
		parts[i] = int32(value)
	}
	var build int64
	if len(components) > 4 {
		value, err := strconv.ParseInt(components[4], 10, 64)
		if err != nil {
			return KineticaVersion{}, notANumberError(components[4])
		}
		build = value
	}
	return NewKineticaVersionWithBuild(parts[0], parts[1], parts[2], parts[3], build), nil
}

// notANumberError is the error for text that does not parse as a number.
func notANumberError(text string) error {
	return fmt.Errorf("For input string: \"%s\"", text)
}
