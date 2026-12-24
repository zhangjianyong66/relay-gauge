package main

import (
	"flag"
	"fmt"
	"os"

	"relaygauge/internal/dubiaspackage"
)

func main() {
	if len(os.Args) < 2 {
		fail("usage: dubias-package build|verify")
	}
	switch os.Args[1] {
	case "build":
		build(os.Args[2:])
	case "verify":
		verify(os.Args[2:])
	default:
		fail("unknown command %q", os.Args[1])
	}
}

func build(args []string) {
	flags := flag.NewFlagSet("build", flag.ExitOnError)
	sourceDir := flags.String("source-dir", "", "fixed Dubias source snapshot directory")
	outputDir := flags.String("output-dir", "", "new output directory for the read-only package")
	reviewer := flags.String("reviewer", "", "reviewer identifier recorded in the manifest")
	if err := flags.Parse(args); err != nil {
		fail("parse build options: %v", err)
	}
	if *sourceDir == "" || *outputDir == "" || flags.NArg() != 0 {
		fail("build requires --source-dir, --output-dir, and --reviewer")
	}
	digest, err := dubiaspackage.Build(*sourceDir, *outputDir, *reviewer)
	if err != nil {
		fail("build package: %v", err)
	}
	fmt.Printf("Package built and self-tested. Independently record this digest: %s\n", digest)
}

func verify(args []string) {
	flags := flag.NewFlagSet("verify", flag.ExitOnError)
	packageDir := flags.String("package-dir", "", "package directory")
	trustedDigest := flags.String("trusted-digest", "", "digest provided independently by the release process")
	if err := flags.Parse(args); err != nil {
		fail("parse verify options: %v", err)
	}
	if *packageDir == "" || *trustedDigest == "" || flags.NArg() != 0 {
		fail("verify requires --package-dir and --trusted-digest")
	}
	if err := dubiaspackage.Verify(*packageDir, *trustedDigest, true); err != nil {
		fail("verify package: %v", err)
	}
	fmt.Println("Package digest, read-only mode, pinned SDK load, and score self-test passed.")
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(2)
}
