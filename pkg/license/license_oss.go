//go:build !licensed

package license

import "context"

// CheckLicense in Open Source mode always returns true with zero network calls or telemetry
func CheckLicense(ctx context.Context) (bool, string) {
	return true, ""
}
