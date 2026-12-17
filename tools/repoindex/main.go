// Command repoindex writes the Silo plugin repository index for one release:
// the file an administrator adds under Admin, Plugins, Repositories. It reads
// the plugin manifest and the release's checksums.txt, and lists one binary
// per platform with its download URL and SHA-256.
//
//	go run ./tools/repoindex -version 0.1.0 -checksums dist/checksums.txt -out dist/manifest.json
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

// The JSON shapes Silo reads from a repository URL. The manifest is encoded
// with encoding/json, as Silo decodes it.
type platformBinary struct {
	URL      string `json:"url"`
	Checksum string `json:"checksum,omitempty"`
}

type catalogPackage struct {
	Manifest     *pluginv1.PluginManifest  `json:"manifest"`
	RepoURL      string                    `json:"repo_url,omitempty"`
	ChecksumsURL string                    `json:"checksums_url,omitempty"`
	Binaries     map[string]platformBinary `json:"binaries,omitempty"`
	Tag          string                    `json:"tag,omitempty"`
	SourceCommit string                    `json:"source_commit,omitempty"`
}

type repositoryIndex struct {
	Plugins []catalogPackage `json:"plugins"`
}

var (
	versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)
	assetPattern   = regexp.MustCompile(`^plugin-([a-z0-9]+)-([a-z0-9]+)$`)
	sha256Pattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func main() {
	manifestPath := flag.String("manifest", "manifest.json", "plugin manifest")
	version := flag.String("version", "", "release version, without the leading v")
	repo := flag.String("repo", "refracters/refract-silo", "GitHub repository (owner/name)")
	checksums := flag.String("checksums", "dist/checksums.txt", "the release's checksums.txt")
	commit := flag.String("commit", "", "source commit of the release (optional)")
	out := flag.String("out", "dist/manifest.json", "where to write the index")
	flag.Parse()
	if err := run(*manifestPath, *version, *repo, *checksums, *commit, *out); err != nil {
		fmt.Fprintln(os.Stderr, "repoindex:", err)
		os.Exit(1)
	}
}

func run(manifestPath, version, repo, checksumsPath, commit, out string) error {
	if !versionPattern.MatchString(version) {
		return fmt.Errorf("-version %q is not a semantic version", version)
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return err
	}
	m, err := manifest.Load(raw)
	if err != nil {
		return err
	}
	m.Version = version
	// Each binary carries its own checksum; the manifest's is stamped at run
	// time from the executable.
	m.Checksum = ""
	repoURL := "https://github.com/" + repo
	if m.GetPresentation().GetSourceUrl() != repoURL {
		return fmt.Errorf("manifest source_url %q is not %s", m.GetPresentation().GetSourceUrl(), repoURL)
	}
	tag := "v" + version
	prefix := repoURL + "/releases/download/" + tag + "/"
	binaries, err := readChecksums(checksumsPath, prefix)
	if err != nil {
		return err
	}
	for _, platform := range m.GetSupportedPlatforms() {
		key := platform.GetOs() + "/" + platform.GetArch()
		if _, ok := binaries[key]; !ok {
			return fmt.Errorf("checksums.txt has no binary for %s", key)
		}
	}
	index := repositoryIndex{Plugins: []catalogPackage{{
		Manifest:     m,
		RepoURL:      repoURL,
		ChecksumsURL: prefix + "checksums.txt",
		Binaries:     binaries,
		Tag:          tag,
		SourceCommit: commit,
	}}}
	data, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(out, append(data, '\n'), 0o644)
}

// readChecksums reads sha256sum output: "<hex>  plugin-<os>-<arch>".
func readChecksums(path, prefix string) (map[string]platformBinary, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	binaries := map[string]platformBinary{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return nil, fmt.Errorf("unexpected checksums line %q", scanner.Text())
		}
		sum, name := strings.ToLower(fields[0]), strings.TrimPrefix(fields[1], "*")
		match := assetPattern.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		if !sha256Pattern.MatchString(sum) {
			return nil, fmt.Errorf("checksum of %s is not a SHA-256", name)
		}
		binaries[match[1]+"/"+match[2]] = platformBinary{URL: prefix + name, Checksum: sum}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(binaries) == 0 {
		return nil, errors.New("checksums.txt lists no plugin binaries")
	}
	return binaries, nil
}
