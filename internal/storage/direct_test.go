package storage

import (
	"testing"
	"time"
)

// A link to a bucket on Amazon names the region's own address: the name a
// VPC endpoint for S3 answers for. The dual-stack name minio-go uses by
// default could take a server around the endpoint, and the global one out
// of the region.
func TestPartLinksUseTheRegionsOwnAddress(t *testing.T) {
	for _, region := range []string{"ap-southeast-1", "ap-southeast-3", "us-east-1", "eu-west-1"} {
		for _, endpoint := range []string{"s3.amazonaws.com", "s3." + region + ".amazonaws.com"} {
			c, err := New(Config{Endpoint: endpoint, Region: region, Bucket: "backups", AccessKey: "k", SecretKey: "s", UseSSL: true}, nil)
			if err != nil {
				t.Fatal(err)
			}
			u, _, err := InFolder(c, "argus").PartLink(t.Context(), "db/x.argusdump", "id", 1, "AAAAAAAAAAAAAAAAAAAAAA==", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if want := "backups.s3." + region + ".amazonaws.com"; u.Host != want {
				t.Errorf("%s in %s: %s, want %s", endpoint, region, u.Host, want)
			}
			if u.Path != "/argus/db/x.argusdump" {
				t.Errorf("path %s", u.Path)
			}
		}
	}
}
