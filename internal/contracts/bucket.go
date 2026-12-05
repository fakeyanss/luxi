package contracts

import (
	"net"
	"regexp"
	"strings"
)

var (
	bucketLabelRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*[a-z0-9]$`)
	bucketDigitRE = regexp.MustCompile(`^[0-9]+$`)
)

// ValidateBucketName applies the S3 bucket naming rules that matter to a
// gateway: length, character set, dot placement and IP-like names.
func ValidateBucketName(name string) error {
	if len(name) < 3 || len(name) > 63 {
		return InvalidBucketName(name)
	}
	if !bucketLabelRE.MatchString(name) {
		return InvalidBucketName(name)
	}
	if strings.Contains(name, "..") || strings.Contains(name, "-.") || strings.Contains(name, ".-") {
		return InvalidBucketName(name)
	}
	if bucketDigitRE.MatchString(strings.ReplaceAll(name, ".", "")) && net.ParseIP(name) != nil {
		return InvalidBucketName(name)
	}
	if strings.HasPrefix(name, "sthree-") || strings.HasSuffix(name, "-s3alias") {
		return InvalidBucketName(name)
	}
	return nil
}
