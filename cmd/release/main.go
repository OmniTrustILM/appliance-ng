// Command release validates the release manifest, lists the images to cache and pins ILM operator releases.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/OmniTrustILM/appliance-ng/internal/release"
)

// manifestFlagUsage describes the -f flag that names the release manifest.
const manifestFlagUsage = "release manifest"

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "validate":
		os.Exit(validate(os.Args[2:]))
	case "licences":
		os.Exit(licences(os.Args[2:]))
	case "images":
		os.Exit(images(os.Args[2:]))
	case "pin":
		os.Exit(pin(os.Args[2:]))
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: release validate [-f release.yaml] [--addons addons]")
	fmt.Fprintln(os.Stderr, "       release licences [-f release.yaml]")
	fmt.Fprintln(os.Stderr, "       release images [-f release.yaml] --arch amd64|arm64 [--installer <ref>] [--manager <ref>]")
	fmt.Fprintln(os.Stderr, "       release pin [--root .] --operator <version> [--ilm <version>] [--older-ilm]")
	os.Exit(2)
}

func validate(args []string) int {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	file := fs.String("f", releaseFile, manifestFlagUsage)
	addons := fs.String("addons", "addons", "directory with the add-on files")
	_ = fs.Parse(args)

	m, err := release.Load(*file)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	errs := release.Validate(m, os.DirFS(*addons))
	for _, err := range errs {
		fmt.Fprintln(os.Stderr, err)
	}
	if len(errs) > 0 {
		return 1
	}
	return 0
}

// licences is the release-only check that every shipped image has a settled licence.
func licences(args []string) int {
	fs := flag.NewFlagSet("licences", flag.ExitOnError)
	file := fs.String("f", releaseFile, manifestFlagUsage)
	_ = fs.Parse(args)

	m, err := release.Load(*file)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := release.CheckBrokerLicence(m); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func images(args []string) int {
	fs := flag.NewFlagSet("images", flag.ExitOnError)
	file := fs.String("f", releaseFile, manifestFlagUsage)
	arch := fs.String("arch", "", "target architecture, amd64 or arm64")
	installer := fs.String("installer", "", "installer image reference to add")
	manager := fs.String("manager", "", "manager image reference to add")
	_ = fs.Parse(args)
	if *arch != "amd64" && *arch != "arm64" {
		fmt.Fprintln(os.Stderr, "--arch must be amd64 or arm64")
		return 2
	}

	m, err := release.Load(*file)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for _, ref := range release.CacheList(m, *arch, *installer, *manager) {
		fmt.Println(ref)
	}
	return 0
}
