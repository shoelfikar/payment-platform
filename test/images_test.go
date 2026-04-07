package test

import (
	"os"
	"strings"
	"testing"
)

// An image from scratch has no CA certificates, so every HTTPS call fails. That
// does not show up in tests that run outside a container.
func TestImagesTrustHTTPS(t *testing.T) {
	for _, path := range []string{"../deploy/Dockerfile.dev", "../services/provider-service/Dockerfile", "../services/notification-service/Dockerfile"} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, image, ok := strings.Cut(string(b), "\nFROM scratch\n")
		if !ok || !strings.Contains(image, "COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/") {
			t.Errorf("%s has no CA certificates", path)
		}
	}
}
