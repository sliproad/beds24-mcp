package app_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// The plugin lives at the top of the repository, two folders up from here.
const pluginDir = "../../plugin"

// TestPluginMatchesTheServer keeps the plugin in step with the server it is
// for. The plugin is text: a manifest, the connector's address and two
// skills that tell an assistant which tools to call. Nothing compiles it, so
// a tool that is renamed, or an address that changes, would break it without
// a sound. This test is what makes the sound.
//
// `claude plugin validate ./plugin` checks the plugin's format in full; it
// needs the Claude CLI, so it is run by hand before a release and not here.
func TestPluginMatchesTheServer(t *testing.T) {
	readJSON := func(t *testing.T, path string, into any) {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatalf("%s is not valid JSON: %v", path, err)
		}
	}

	var manifest struct {
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
		Description string `json:"description"`
		License     string `json:"license"`
	}
	readJSON(t, filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), &manifest)

	t.Run("the manifest", func(t *testing.T) {
		if !regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`).MatchString(manifest.Name) {
			t.Errorf("the plugin's name %q is not kebab-case", manifest.Name)
		}
		// Names that begin like this are reserved and refused.
		for _, reserved := range []string{"claude", "anthropic", "cc-plugin-"} {
			if strings.HasPrefix(manifest.Name, reserved) {
				t.Errorf("the plugin's name %q starts with the reserved %q", manifest.Name, reserved)
			}
		}
		// The demo spec asks for both labels wherever the demo is listed.
		for _, where := range []string{manifest.DisplayName, manifest.Description} {
			if !strings.Contains(strings.ToLower(where), "unofficial") {
				t.Errorf("%q does not say that the plugin is unofficial", where)
			}
		}
		wantContains(t, manifest.Description, "Demo, not production.")
		wantContains(t, manifest.Description, "not affiliated with Beds24")
		wantEqual(t, "license", manifest.License, "MIT")
	})

	t.Run("the marketplace file lists this plugin", func(t *testing.T) {
		var marketplace struct {
			Name    string `json:"name"`
			Plugins []struct {
				Name   string `json:"name"`
				Source string `json:"source"`
			} `json:"plugins"`
		}
		readJSON(t, filepath.Join("..", "..", ".claude-plugin", "marketplace.json"), &marketplace)
		wantEqual(t, "number of plugins", len(marketplace.Plugins), 1)
		wantEqual(t, "plugin name", marketplace.Plugins[0].Name, manifest.Name)
		wantEqual(t, "plugin folder", marketplace.Plugins[0].Source, "./plugin")
	})

	t.Run("the connector's address is the one the server is deployed at", func(t *testing.T) {
		var connectors struct {
			Servers map[string]struct {
				Type string `json:"type"`
				URL  string `json:"url"`
			} `json:"mcpServers"`
		}
		readJSON(t, filepath.Join(pluginDir, ".mcp.json"), &connectors)
		wantEqual(t, "number of connectors", len(connectors.Servers), 1)
		connector := connectors.Servers["beds24"]
		wantEqual(t, "type", connector.Type, "http")

		// fly.toml is where the public address is set. An app compares the
		// address it was given with the one the server reports, character by
		// character, so the two files must agree.
		deploy, err := os.ReadFile(filepath.Join("..", "..", "fly.toml"))
		if err != nil {
			t.Fatal(err)
		}
		public := regexp.MustCompile(`(?m)^\s*PUBLIC_URL\s*=\s*"([^"]+)"`).FindSubmatch(deploy)
		if public == nil {
			t.Fatal("fly.toml sets no PUBLIC_URL")
		}
		wantEqual(t, "address", connector.URL, string(public[1])+"/mcp")
	})

	t.Run("the skills", func(t *testing.T) {
		// The names of the tools the server really has.
		h := newHarness(t)
		s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)
		listed, err := s.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var tools []string
		for _, tool := range listed.Tools {
			tools = append(tools, tool.Name)
		}

		folders, err := filepath.Glob(filepath.Join(pluginDir, "skills", "*"))
		if err != nil {
			t.Fatal(err)
		}
		wantEqual(t, "number of skills", len(folders), 2)

		// Anything in backticks that looks like a tool: a verb, an
		// underscore, more words.
		toolLike := regexp.MustCompile("`((?:list|get|search|show|preview|update|add|create|delete|cancel)_[a-z_]+)`")
		// Outside Claude Code, a skill may use these fields and no others.
		allowedFields := []string{"name", "description", "license", "compatibility", "metadata", "allowed-tools"}

		for _, folder := range folders {
			name := filepath.Base(folder)
			raw, err := os.ReadFile(filepath.Join(folder, "SKILL.md"))
			if err != nil {
				t.Errorf("skill %s: %v", name, err)
				continue
			}
			text := string(raw)
			parts := strings.SplitN(text, "---\n", 3)
			if len(parts) != 3 || parts[0] != "" {
				t.Errorf("skill %s does not start with a block between two --- lines", name)
				continue
			}
			fields := map[string]string{}
			for _, line := range strings.Split(strings.TrimSpace(parts[1]), "\n") {
				key, value, found := strings.Cut(line, ":")
				if !found {
					t.Errorf("skill %s: cannot read the line %q in its opening block", name, line)
					continue
				}
				fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
			}
			for field := range fields {
				if !slices.Contains(allowedFields, field) {
					t.Errorf("skill %s uses the field %q, which only Claude Code accepts", name, field)
				}
			}
			wantEqual(t, "name of skill "+name, fields["name"], name)
			if n := utf8.RuneCountInString(fields["name"]); n > 64 {
				t.Errorf("skill %s: the name has %d characters, the limit is 64", name, n)
			}
			switch n := utf8.RuneCountInString(fields["description"]); {
			case n == 0:
				t.Errorf("skill %s has no description; the description is what makes an assistant pick it", name)
			case n > 1024:
				t.Errorf("skill %s: the description has %d characters, the limit is 1024", name, n)
			}

			// Every tool a skill names must exist, under that exact name.
			named := toolLike.FindAllStringSubmatch(parts[2], -1)
			if len(named) == 0 {
				t.Errorf("skill %s names no tool at all", name)
			}
			for _, match := range named {
				if !slices.Contains(tools, match[1]) {
					t.Errorf("skill %s names the tool %s, which the server does not have", name, match[1])
				}
			}
			// Guest text is data. Both skills pass it on, so both say so.
			wantContains(t, parts[2], "written by guests")
		}
	})
}

// TestRegistryListingMatchesTheServer does for server.json, the file that
// lists the server in the MCP registry, what the test above does for the
// plugin: its address must be the one the server is deployed at, and it must
// carry the labels the demo spec asks for wherever the demo is listed.
func TestRegistryListingMatchesTheServer(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "server.json"))
	if err != nil {
		t.Fatal(err)
	}
	var listing struct {
		Name        string `json:"name"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Version     string `json:"version"`
		Repository  struct {
			URL    string `json:"url"`
			Source string `json:"source"`
		} `json:"repository"`
		Icons []struct {
			Source string `json:"src"`
		} `json:"icons"`
		Remotes []struct {
			Type string `json:"type"`
			URL  string `json:"url"`
		} `json:"remotes"`
	}
	if err := json.Unmarshal(raw, &listing); err != nil {
		t.Fatalf("server.json is not valid JSON: %v", err)
	}

	// The name's first part says who may publish it: the GitHub
	// organisation the repository belongs to.
	wantEqual(t, "name", listing.Name, "io.github.sliproad/beds24-mcp")
	wantEqual(t, "repository", listing.Repository.URL, "https://github.com/sliproad/beds24-mcp")
	wantEqual(t, "repository source", listing.Repository.Source, "github")
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(listing.Version) {
		t.Errorf("version %q is not three numbers with dots", listing.Version)
	}

	// The registry cuts nothing off: a description over 100 characters, or
	// a title over 100, is refused.
	if n := utf8.RuneCountInString(listing.Description); n > 100 {
		t.Errorf("the description has %d characters, the registry allows 100", n)
	}
	wantContains(t, listing.Description, "Demo, not production.")
	wantContains(t, listing.Description, "not affiliated with Beds24")
	wantContains(t, strings.ToLower(listing.Title), "unofficial")

	deploy, err := os.ReadFile(filepath.Join("..", "..", "fly.toml"))
	if err != nil {
		t.Fatal(err)
	}
	public := regexp.MustCompile(`(?m)^\s*PUBLIC_URL\s*=\s*"([^"]+)"`).FindSubmatch(deploy)
	if public == nil {
		t.Fatal("fly.toml sets no PUBLIC_URL")
	}
	wantEqual(t, "number of addresses", len(listing.Remotes), 1)
	wantEqual(t, "transport", listing.Remotes[0].Type, "streamable-http")
	wantEqual(t, "address", listing.Remotes[0].URL, string(public[1])+"/mcp")
	wantEqual(t, "number of icons", len(listing.Icons), 1)
	wantEqual(t, "icon", listing.Icons[0].Source, string(public[1])+"/icon.png")
}
