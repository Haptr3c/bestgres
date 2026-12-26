// Package fips checks that the database image fits an operator that runs in FIPS mode.
package fips

import (
	"crypto/fips140"
	"fmt"
	"log"
	"os/exec"
	"strings"
)

// RequireProvider ends the program if it runs in FIPS mode, but OpenSSL in the image around it has other
// cryptography than a FIPS provider. A cluster can name its own image, and would otherwise run without
// FIPS mode unnoticed.
func RequireProvider() {
	if !fips140.Enabled() {
		return
	}
	output, err := exec.Command("openssl", "list", "-providers").CombinedOutput()
	if err != nil {
		log.Fatalf("The operator runs in FIPS mode, but OpenSSL in the database image does not work: %v: %s", err, output)
	}
	if err := checkProviders(string(output)); err != nil {
		log.Fatalf("The operator runs in FIPS mode, but the database image does not: %v. Use an image with -fips in its tag.", err)
	}
	log.Printf("FIPS mode: Go Cryptographic Module %s, and OpenSSL with %s", fips140.Version(), strings.Join(strings.Fields(string(output)), " "))
}

// checkProviders reads the output of "openssl list -providers", where the name of each provider is
// indented by two spaces and its properties by four
func checkProviders(output string) error {
	found := false
	for _, line := range strings.Split(output, "\n") {
		if !strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "   ") {
			continue
		}
		switch name := strings.TrimSpace(line); name {
		case "fips":
			found = true
		case "base": // reads and writes files, without cryptography
		default:
			return fmt.Errorf("OpenSSL uses the provider %q", name)
		}
	}
	if !found {
		return fmt.Errorf("OpenSSL has no FIPS provider")
	}
	return nil
}
