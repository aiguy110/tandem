// Package setup implements Tandem's interactive configuration wizard: an
// operator-facing prompt sequence, reached with `tandem setup` from a real
// terminal, that writes the persisted `settings:` block to
// $TANDEM_HOME/config.yml and optionally installs the systemd --user service.
package setup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/buildinfo"
	"github.com/aiguy110/tandem/internal/config"
)

// Run drives the interactive setup wizard: it reads answers from in, prints
// prompts and status to out, and persists the resulting settings under the
// resolved TANDEM_HOME.
func Run(ctx context.Context, in io.Reader, out io.Writer) error {
	home, err := resolveHome()
	if err != nil {
		return fmt.Errorf("resolve TANDEM_HOME: %w", err)
	}

	existing, err := config.LoadSettings(home)
	if err != nil {
		return fmt.Errorf("load existing settings: %w", err)
	}

	r := bufio.NewReader(in)
	fmt.Fprintln(out, "Tandem setup")
	fmt.Fprintln(out, "------------")
	fmt.Fprintf(out, "Configuring %s. Press enter to accept the bracketed default.\n\n", config.ConfigFilePath(home))
	launched, err := offerClaudeGuide(ctx, r, out, home, existing)
	if err != nil {
		return err
	}
	if launched {
		return nil
	}

	settings, err := promptSettings(r, out, existing)
	if err != nil {
		return err
	}

	settings.ConfigVersion = config.CurrentConfigVersion
	if err := config.SaveSettings(home, settings); err != nil {
		return fmt.Errorf("save settings: %w", err)
	}
	fmt.Fprintf(out, "\nSettings written to %s\n", config.ConfigFilePath(home))

	if runtime.GOOS == "linux" {
		if _, lookErr := exec.LookPath("systemctl"); lookErr == nil {
			if err := offerServiceInstall(r, out, home, settings); err != nil {
				fmt.Fprintf(out, "warning: systemd service setup failed: %v\n", err)
			}
		}
	}

	return nil
}

// RunClaudeGuide starts Claude Code's normal interactive REPL with a prompt
// tailored to this installation's configuration compatibility state.
func RunClaudeGuide(ctx context.Context, out io.Writer) error {
	home, err := resolveHome()
	if err != nil {
		return fmt.Errorf("resolve TANDEM_HOME: %w", err)
	}
	existing, err := config.LoadSettings(home)
	if err != nil {
		return fmt.Errorf("load existing settings: %w", err)
	}
	return launchClaudeGuide(ctx, out, home, existing)
}

// Complete records that an operator (or their setup agent) has completed the
// current compatibility guide without rewriting any other configuration.
func Complete(out io.Writer) error {
	home, err := resolveHome()
	if err != nil {
		return fmt.Errorf("resolve TANDEM_HOME: %w", err)
	}
	settings, err := config.LoadSettings(home)
	if err != nil {
		return fmt.Errorf("load existing settings: %w", err)
	}
	settings.ConfigVersion = config.CurrentConfigVersion
	if err := config.SaveSettings(home, settings); err != nil {
		return fmt.Errorf("save settings: %w", err)
	}
	fmt.Fprintf(out, "Configuration compatibility version %d recorded in %s\n", config.CurrentConfigVersion, config.ConfigFilePath(home))
	return nil
}

func offerClaudeGuide(ctx context.Context, r *bufio.Reader, out io.Writer, home string, settings config.Settings) (bool, error) {
	exists, err := configExists(home)
	if err != nil {
		return false, err
	}
	defaultChoice := "1"
	switch {
	case !exists:
		fmt.Fprintln(out, "No Tandem configuration exists yet. Claude Code can guide a fresh setup.")
	case settings.ConfigVersion < config.CurrentConfigVersion:
		fmt.Fprintf(out, "This configuration has compatibility version %d; Tandem now uses version %d.\n", settings.ConfigVersion, config.CurrentConfigVersion)
		fmt.Fprintln(out, "Claude Code can review the release-specific setup guide and help make any needed changes.")
	default:
		fmt.Fprintf(out, "This configuration's compatibility version (%d) is already up-to-date with this Tandem build. A Claude Code review is probably not necessary.\n", settings.ConfigVersion)
		defaultChoice = "2"
	}
	fmt.Fprintln(out, "  1) Launch Claude Code setup guide")
	fmt.Fprintln(out, "  2) Continue with Tandem's manual prompts")
	answer, err := ask(r, out, "Choose", defaultChoice)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	switch answer {
	case "1", "claude":
		return true, launchClaudeGuide(ctx, out, home, settings)
	case "2", "manual":
		return false, nil
	default:
		return false, fmt.Errorf("%q is not a valid choice", answer)
	}
}

// ConfigNeedsReview reports whether an existing config was written for an
// older configuration compatibility version than this build supports.
func ConfigNeedsReview(home string) (bool, error) {
	settings, err := config.LoadSettings(home)
	if err != nil {
		return false, err
	}
	exists, err := configExists(home)
	if err != nil {
		return false, err
	}
	return exists && settings.ConfigVersion < config.CurrentConfigVersion, nil
}

func configExists(home string) (bool, error) {
	_, err := os.Stat(config.ConfigFilePath(home))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("stat %s: %w", config.ConfigFilePath(home), err)
}

func launchClaudeGuide(ctx context.Context, out io.Writer, home string, settings config.Settings) error {
	if _, err := exec.LookPath("claude"); err != nil {
		return fmt.Errorf("Claude Code is required for the guided setup option: %w", err)
	}
	prompt, err := claudeGuidePrompt(home, settings)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "\nStarting Claude Code. Return here when the guided session is finished.")
	cmd := exec.CommandContext(ctx, "claude", prompt)
	cmd.Stdin = os.Stdin
	cmd.Stdout = out
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run Claude Code setup guide: %w", err)
	}
	return nil
}

func claudeGuidePrompt(home string, settings config.Settings) (string, error) {
	version := buildinfo.Version
	if version == "" || version == "dev" {
		version = "master"
	}
	exists, err := configExists(home)
	if err != nil {
		return "", err
	}
	state := fmt.Sprintf("an existing configuration at %s, with compatibility version %d", config.ConfigFilePath(home), settings.ConfigVersion)
	guidance := "Review its compatibility with this build and make any needed changes."
	if !exists {
		state = "a fresh Tandem installation"
		guidance = "Guide the user through creating its initial configuration."
	} else if settings.ConfigVersion >= config.CurrentConfigVersion {
		guidance = "Its compatibility version is already up-to-date with this build, so explain that a review is probably unnecessary; only make changes the user explicitly requests."
	}
	return fmt.Sprintf(`Help the user configure Tandem. This is %s. Tandem is running release %s and its current configuration compatibility version is %d.

Read the release-specific setup guide first:
https://github.com/aiguy110/tandem/blob/%s/docs/setup-agent.md

%s Inspect the existing configuration if present, explain any changes before making them, and preserve unrelated agent catalog settings. When configuration is complete, tell the user to run: tandem setup --complete`, state, buildinfo.Version, config.CurrentConfigVersion, version, guidance), nil
}

func resolveHome() (string, error) {
	if h := os.Getenv("TANDEM_HOME"); h != "" {
		return h, nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(homeDir, ".tandem"), nil
}

// ask prints prompt with the bracketed default, reads one line from r, and
// returns the trimmed answer or def if the line was empty. On read error
// (including io.EOF) it returns def and the error so callers can decide
// whether to abort or treat it as "accept defaults".
func ask(r *bufio.Reader, out io.Writer, prompt, def string) (string, error) {
	fmt.Fprintf(out, "%s [%s]: ", prompt, def)
	line, err := r.ReadString('\n')
	line = strings.TrimSpace(line)
	if err != nil && !errors.Is(err, io.EOF) {
		return def, err
	}
	if line == "" {
		if err != nil {
			return def, err
		}
		return def, nil
	}
	return line, nil
}

func expandHome(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		if homeDir, err := os.UserHomeDir(); err == nil {
			if path == "~" {
				return homeDir
			}
			return filepath.Join(homeDir, path[2:])
		}
	}
	return path
}

// promptSettings walks the operator through each setting in order. Reaching
// EOF on stdin (e.g. piped/non-interactive input running out) is treated as
// "accept the default for everything remaining": ask() already substitutes
// the default value on EOF, so each step here just needs to stop looping and
// move on rather than re-prompting.
func promptSettings(r *bufio.Reader, out io.Writer, existing config.Settings) (config.Settings, error) {
	var settings config.Settings

	// 1. Project roots.
	rootsDefault := strings.Join(existing.ProjectRoots, ", ")
	if rootsDefault == "" {
		rootsDefault = expandHome("~/Projects")
	}
	rootsAnswer, err := ask(r, out, "Project roots (comma-separated)", rootsDefault)
	if err != nil && !errors.Is(err, io.EOF) {
		return settings, fmt.Errorf("read project roots: %w", err)
	}
	settings.ProjectRoots = splitRoots(rootsAnswer)
	atEOF := errors.Is(err, io.EOF)

	// 2. Bind address.
	bindDefault := existing.Bind
	if bindDefault == "" {
		bindDefault = "127.0.0.1"
	}
	settings.Bind = bindDefault
	if !atEOF {
		bindAnswer, err := ask(r, out, "Bind address", bindDefault)
		if err != nil && !errors.Is(err, io.EOF) {
			return settings, fmt.Errorf("read bind address: %w", err)
		}
		settings.Bind = bindAnswer
		atEOF = errors.Is(err, io.EOF)
	}

	// 3. Port.
	portDefault := existing.Port
	if portDefault == 0 {
		portDefault = 7717
	}
	settings.Port = portDefault
	for !atEOF {
		portAnswer, err := ask(r, out, "Port", strconv.Itoa(portDefault))
		if err != nil && !errors.Is(err, io.EOF) {
			return settings, fmt.Errorf("read port: %w", err)
		}
		atEOF = errors.Is(err, io.EOF)
		port, convErr := strconv.Atoi(portAnswer)
		if convErr != nil {
			fmt.Fprintf(out, "  %q is not a valid port number, try again.\n", portAnswer)
			if atEOF {
				break
			}
			continue
		}
		settings.Port = port
		break
	}

	// 4. Shared browser.
	browserSettings, browserEOF, err := promptBrowser(r, out, existing, atEOF)
	if err != nil {
		return settings, err
	}
	settings.BrowserDriver = browserSettings.BrowserDriver
	settings.SteelBaseURL = browserSettings.SteelBaseURL
	settings.SteelAPIKey = browserSettings.SteelAPIKey
	atEOF = browserEOF

	// 5. Bun runtime. The retired `node` block is dropped here, so a setup run
	// migrates an older config.yml.
	bun, err := promptBun(r, out, existing.Bun, atEOF)
	if err != nil && !errors.Is(err, io.EOF) {
		return settings, fmt.Errorf("read bun runtime: %w", err)
	}
	settings.Bun = bun
	settings.LegacyNode = config.NodeSettings{}

	// 6. Shared language model for transcript-derived features.
	languageModel, languageEOF, err := promptLanguageModel(r, out, existing.LanguageModel, existing.Voice, atEOF)
	if err != nil {
		return settings, fmt.Errorf("read language model settings: %w", err)
	}
	settings.LanguageModel = languageModel
	atEOF = languageEOF

	// 7. Optional spoken agent responses.
	voiceSettings, err := promptVoice(r, out, existing.Voice, atEOF)
	if err != nil && !errors.Is(err, io.EOF) {
		return settings, fmt.Errorf("read voice settings: %w", err)
	}
	// A write through the current wizard migrates the original voice-scoped
	// Chat Completions values into settings.languageModel.
	if settings.LanguageModel.Endpoint != "" {
		voiceSettings.LegacyCleanupEndpoint = ""
		voiceSettings.LegacyCleanupAPIKey = ""
		voiceSettings.LegacyCleanupModel = ""
		voiceSettings.LegacyCleanupInstructions = ""
	}
	settings.Voice = voiceSettings

	return settings, nil
}

func promptLanguageModel(r *bufio.Reader, out io.Writer, existing config.LanguageModelSettings, legacy config.VoiceSettings, atEOF bool) (config.LanguageModelSettings, bool, error) {
	fmt.Fprintln(out, "\nShared language model (optional):")
	fmt.Fprintln(out, "  Tandem uses this OpenAI-compatible Chat Completions endpoint for spoken-response preparation today,")
	fmt.Fprintln(out, "  and it is the shared configuration for future conversation summaries and automatic titles.")
	fmt.Fprintln(out, "  Paid: https://developers.openai.com/api/docs/guides/text-generation")
	fmt.Fprintln(out, "  Local/open-weight: https://docs.ollama.com/api/openai-compatibility or https://localai.io/")
	if atEOF {
		result := existing
		if result.Endpoint == "" {
			result.Endpoint = legacy.LegacyCleanupEndpoint
		}
		if result.APIKey == "" {
			result.APIKey = legacy.LegacyCleanupAPIKey
		}
		if result.Model == "" {
			result.Model = legacy.LegacyCleanupModel
		}
		return result, true, nil
	}
	def := "N"
	if existing.Endpoint != "" || legacy.LegacyCleanupEndpoint != "" {
		def = "Y"
	}
	enabled, err := ask(r, out, "Configure a shared language model? [y/N]", def)
	if err != nil && !errors.Is(err, io.EOF) {
		return config.LanguageModelSettings{}, false, err
	}
	if !strings.EqualFold(enabled, "y") && !strings.EqualFold(enabled, "yes") {
		return config.LanguageModelSettings{}, errors.Is(err, io.EOF), nil
	}
	result := existing
	if result.Endpoint == "" {
		result.Endpoint = legacy.LegacyCleanupEndpoint
	}
	if result.APIKey == "" {
		result.APIKey = legacy.LegacyCleanupAPIKey
	}
	if result.Model == "" {
		result.Model = legacy.LegacyCleanupModel
	}
	fields := []struct {
		label    string
		value    *string
		fallback string
	}{
		{"Chat Completions endpoint", &result.Endpoint, "https://api.openai.com/v1/chat/completions"},
		{"Language model API key (optional; input is visible, config is owner-only)", &result.APIKey, ""},
		{"Language model", &result.Model, "gpt-5.6-luna"},
	}
	for _, field := range fields {
		fallback := *field.value
		if fallback == "" {
			fallback = field.fallback
		}
		answer, fieldErr := ask(r, out, field.label, fallback)
		*field.value = answer
		if fieldErr != nil {
			if errors.Is(fieldErr, io.EOF) {
				return result, true, nil
			}
			return config.LanguageModelSettings{}, false, fieldErr
		}
	}
	return result, false, nil
}

func promptVoice(r *bufio.Reader, out io.Writer, existing config.VoiceSettings, atEOF bool) (config.VoiceSettings, error) {
	fmt.Fprintln(out, "\nSpoken agent responses (optional):")
	fmt.Fprintln(out, "  Tandem prepares an agent message with the shared language model, then sends it to an")
	fmt.Fprintln(out, "  OpenAI-compatible Speech endpoint.")
	fmt.Fprintln(out, "  Paid: https://developers.openai.com/api/docs/guides/text-to-speech")
	fmt.Fprintln(out, "        https://platform.openai.com/docs/api-reference/audio/createSpeech")
	fmt.Fprintln(out, "  Local language model: https://docs.ollama.com/api/openai-compatibility")
	fmt.Fprintln(out, "  Local speech: https://github.com/remsky/Kokoro-FastAPI or https://localai.io/")
	if atEOF {
		return existing, nil
	}
	def := "N"
	if existing.Enabled {
		def = "Y"
	}
	enabled, err := ask(r, out, "Configure spoken responses? [y/N]", def)
	if err != nil && !errors.Is(err, io.EOF) {
		return config.VoiceSettings{}, err
	}
	if !strings.EqualFold(enabled, "y") && !strings.EqualFold(enabled, "yes") {
		return config.VoiceSettings{}, err
	}

	result := existing
	result.Enabled = true
	if result.Instructions == "" {
		result.Instructions = result.LegacyCleanupInstructions
	}
	askField := func(label, current, fallback string) error {
		if current == "" {
			current = fallback
		}
		value, askErr := ask(r, out, label, current)
		if askErr != nil && !errors.Is(askErr, io.EOF) {
			return askErr
		}
		switch label {
		case "Speech preparation instructions":
			result.Instructions = value
		case "Speech endpoint":
			result.TTSEndpoint = value
		case "Speech API key (optional; input is visible, config is owner-only)":
			result.TTSAPIKey = value
		case "Speech model":
			result.TTSModel = value
		case "Voice":
			result.TTSVoice = value
		case "Audio format":
			result.TTSFormat = value
		}
		return askErr
	}
	fields := []struct{ label, current, fallback string }{
		{"Speech preparation instructions", result.Instructions, config.DefaultVoicePreparationInstructions},
		{"Speech endpoint", result.TTSEndpoint, "https://api.openai.com/v1/audio/speech"},
		{"Speech API key (optional; input is visible, config is owner-only)", result.TTSAPIKey, ""},
		{"Speech model", result.TTSModel, "tts-1"},
		{"Voice", result.TTSVoice, "alloy"},
		{"Audio format", result.TTSFormat, "mp3"},
	}
	for _, field := range fields {
		if fieldErr := askField(field.label, field.current, field.fallback); fieldErr != nil {
			if errors.Is(fieldErr, io.EOF) {
				return result, nil
			}
			return config.VoiceSettings{}, fieldErr
		}
	}
	return result, err
}

func promptBrowser(r *bufio.Reader, out io.Writer, existing config.Settings, atEOF bool) (config.Settings, bool, error) {
	result := config.Settings{BrowserDriver: "local"}
	chromium, _ := discoverChromium()

	fmt.Fprintln(out, "\nShared browser:")
	if chromium != "" {
		fmt.Fprintf(out, "  1) Local Chrome/Chromium (recommended; detected %s)\n", chromium)
	} else {
		fmt.Fprintln(out, "  1) Local Chrome/Chromium (none detected; install Chrome/Chromium before using browser tools)")
	}
	fmt.Fprintln(out, "  2) Steel browser service (local Docker container, remote server, or Steel Cloud)")

	def := "1"
	if existing.BrowserDriver == "steel" {
		def = "2"
	}
	if atEOF {
		if def == "2" && existing.SteelBaseURL != "" {
			result.BrowserDriver = "steel"
			result.SteelBaseURL = existing.SteelBaseURL
			result.SteelAPIKey = existing.SteelAPIKey
		}
		printBrowserSummary(out, result, chromium)
		return result, true, nil
	}

	for {
		answer, err := ask(r, out, "Choose", def)
		if err != nil && !errors.Is(err, io.EOF) {
			return result, false, fmt.Errorf("read browser choice: %w", err)
		}
		eof := errors.Is(err, io.EOF)
		switch answer {
		case "1", "local":
			printBrowserSummary(out, result, chromium)
			return result, eof, nil
		case "2", "steel":
			steel, steelEOF, err := promptSteel(r, out, existing, eof)
			if err != nil {
				return result, false, err
			}
			if steel.BrowserDriver == "local" {
				printBrowserSummary(out, steel, chromium)
			}
			return steel, steelEOF, nil
		default:
			fmt.Fprintf(out, "  %q is not a valid choice, enter 1 or 2.\n", answer)
			if eof {
				printBrowserSummary(out, result, chromium)
				return result, true, nil
			}
		}
	}
}

func promptSteel(r *bufio.Reader, out io.Writer, existing config.Settings, atEOF bool) (config.Settings, bool, error) {
	result := config.Settings{BrowserDriver: "local"}
	dockerPath, dockerErr := exec.LookPath("docker")
	dockerReady := false
	if dockerErr == nil {
		check := exec.Command(dockerPath, "info", "--format", "{{.ServerVersion}}")
		check.Stdout = io.Discard
		check.Stderr = io.Discard
		dockerReady = check.Run() == nil
	}

	fmt.Fprintln(out, "\nSteel service:")
	if dockerReady {
		fmt.Fprintln(out, "  1) Start and manage a local Steel container with Docker (Docker is ready)")
	} else if dockerErr == nil {
		fmt.Fprintln(out, "  1) Start and manage a local Steel container with Docker (Docker is installed, but its daemon is unavailable)")
	} else {
		fmt.Fprintln(out, "  1) Start and manage a local Steel container with Docker (Docker is not installed)")
	}
	fmt.Fprintln(out, "  2) Connect to an existing Steel service")
	fmt.Fprintln(out, "  3) Go back and use local Chrome/Chromium")

	if atEOF {
		return result, true, nil
	}
	for {
		answer, err := ask(r, out, "Choose", "2")
		if err != nil && !errors.Is(err, io.EOF) {
			return result, false, fmt.Errorf("read Steel provider: %w", err)
		}
		eof := errors.Is(err, io.EOF)
		switch answer {
		case "1":
			if !dockerReady {
				fmt.Fprintln(out, "  Docker is not ready. Start/install Docker, connect to an existing Steel service, or choose local Chrome/Chromium.")
				if eof {
					return result, true, nil
				}
				continue
			}
			fmt.Fprintln(out, "Starting Tandem's Steel container as `tandem-steel`...")
			if err := startSteelContainer(dockerPath); err != nil {
				fmt.Fprintf(out, "  Could not start Steel: %v\n", err)
				if eof {
					return result, true, nil
				}
				continue
			}
			baseURL := "http://localhost:3000"
			if err := waitForSteel(baseURL, "", 20*time.Second); err != nil {
				fmt.Fprintf(out, "  Steel container started, but its API is not ready: %v\n", err)
				if eof {
					return result, true, nil
				}
				continue
			}
			result.BrowserDriver = "steel"
			result.SteelBaseURL = baseURL
			printBrowserSummary(out, result, "")
			return result, eof, nil
		case "2":
			steel, urlEOF, err := promptExistingSteel(r, out, existing, eof)
			return steel, urlEOF, err
		case "3":
			return result, eof, nil
		default:
			fmt.Fprintf(out, "  %q is not a valid choice, enter 1, 2, or 3.\n", answer)
			if eof {
				return result, true, nil
			}
		}
	}
}

func promptExistingSteel(r *bufio.Reader, out io.Writer, existing config.Settings, atEOF bool) (config.Settings, bool, error) {
	result := config.Settings{BrowserDriver: "local"}
	if atEOF {
		return result, true, nil
	}
	urlDefault := existing.SteelBaseURL
	if urlDefault == "" {
		urlDefault = "http://localhost:3000"
	}
	for {
		baseURL, err := ask(r, out, "Steel base URL", urlDefault)
		if err != nil && !errors.Is(err, io.EOF) {
			return result, false, fmt.Errorf("read Steel base URL: %w", err)
		}
		eof := errors.Is(err, io.EOF)
		parsed, parseErr := url.ParseRequestURI(baseURL)
		if parseErr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			fmt.Fprintf(out, "  %q is not a valid http(s) URL, try again.\n", baseURL)
			if eof {
				return result, true, nil
			}
			continue
		}
		apiKey, keyErr := promptSteelAPIKey(r, out, existing.SteelAPIKey)
		if keyErr != nil && !errors.Is(keyErr, io.EOF) {
			return result, false, fmt.Errorf("read Steel API key: %w", keyErr)
		}
		eof = eof || errors.Is(keyErr, io.EOF)
		fmt.Fprintf(out, "Checking %s...\n", strings.TrimRight(baseURL, "/"))
		if checkErr := waitForSteel(baseURL, apiKey, 5*time.Second); checkErr != nil {
			fmt.Fprintf(out, "  Could not reach Steel: %v\n", checkErr)
			if eof {
				return result, true, nil
			}
			retry, retryErr := ask(r, out, "Retry URL, save anyway, or use local? (retry/save/local)", "retry")
			if retryErr != nil && !errors.Is(retryErr, io.EOF) {
				return result, false, retryErr
			}
			switch strings.ToLower(retry) {
			case "save":
			case "local":
				return result, errors.Is(retryErr, io.EOF), nil
			default:
				continue
			}
		}
		result.BrowserDriver = "steel"
		result.SteelBaseURL = strings.TrimRight(baseURL, "/")
		result.SteelAPIKey = apiKey
		printBrowserSummary(out, result, "")
		return result, eof, nil
	}
}

func promptSteelAPIKey(r *bufio.Reader, out io.Writer, existing string) (string, error) {
	if existing != "" {
		keep, err := ask(r, out, "Keep the existing Steel API key? (y/N)", "y")
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		if strings.EqualFold(keep, "y") || strings.EqualFold(keep, "yes") {
			return existing, err
		}
	}
	return ask(r, out, "Steel API key (optional; input is visible, config is owner-only)", "")
}

func discoverChromium() (string, error) {
	names := []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome"}
	if runtime.GOOS == "darwin" {
		names = append([]string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Chromium.app/Contents/MacOS/Chromium"}, names...)
	}
	for _, name := range names {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", errors.New("Chrome/Chromium not found")
}

func startSteelContainer(dockerPath string) error {
	inspect := exec.Command(dockerPath, "inspect", "tandem-steel")
	inspect.Stdout = io.Discard
	inspect.Stderr = io.Discard
	if inspect.Run() == nil {
		update := exec.Command(dockerPath, "update", "--restart", "unless-stopped", "tandem-steel")
		update.Stdout = io.Discard
		update.Stderr = io.Discard
		if err := update.Run(); err != nil {
			return fmt.Errorf("set tandem-steel restart policy: %w", err)
		}
		out, err := exec.Command(dockerPath, "start", "tandem-steel").CombinedOutput()
		if err != nil {
			return fmt.Errorf("docker start tandem-steel: %s", strings.TrimSpace(string(out)))
		}
		return nil
	}
	args := []string{"run", "-d", "--name", "tandem-steel", "--restart", "unless-stopped", "--shm-size=2g",
		"-p", "3000:3000", "-p", "9223:9223", "-e", "CHROME_HEADLESS=false", "-e", "DISPLAY=:10",
		"--entrypoint", "/bin/sh", "ghcr.io/steel-dev/steel-browser:latest",
		"-c", "Xvfb :10 -screen 0 1920x1080x24 -nolisten tcp & exec /app/api/entrypoint.sh"}
	out, err := exec.Command(dockerPath, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker run tandem-steel: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

func waitForSteel(baseURL, apiKey string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 2 * time.Second}
	var lastErr error
	for {
		req, err := http.NewRequest(http.MethodGet, strings.TrimRight(baseURL, "/")+"/", nil)
		if err != nil {
			return err
		}
		if apiKey != "" {
			req.Header.Set("steel-api-key", apiKey)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode < http.StatusInternalServerError {
				return nil
			}
			lastErr = fmt.Errorf("server returned %s", resp.Status)
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return lastErr
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func printBrowserSummary(out io.Writer, settings config.Settings, chromium string) {
	if settings.BrowserDriver == "steel" {
		auth := "no API key"
		if settings.SteelAPIKey != "" {
			auth = "API key configured"
		}
		fmt.Fprintf(out, "Browser readiness: Steel at %s (%s).\n", settings.SteelBaseURL, auth)
		return
	}
	if chromium != "" {
		fmt.Fprintf(out, "Browser readiness: local Chrome/Chromium at %s.\n", chromium)
	} else {
		fmt.Fprintln(out, "Browser readiness: local selected; Chrome/Chromium must be installed before browser tools are used.")
	}
}

func splitRoots(answer string) []string {
	parts := strings.Split(answer, ",")
	roots := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		roots = append(roots, expandHome(p))
	}
	return roots
}

// promptBun prompts for the Bun runtime choice. If atEOF is already true (a
// prior prompt hit EOF on stdin), it skips straight to the default choice rather
// than attempting another read. The managed runtime is the default: it is the
// version Tandem tests against and needs nothing preinstalled.
func promptBun(r *bufio.Reader, out io.Writer, existing config.BunSettings, atEOF bool) (config.BunSettings, error) {
	bunPath, lookErr := exec.LookPath("bun")
	detected := lookErr == nil
	bunPath = config.StableExecutablePath(bunPath)
	var version string
	if detected {
		if v, err := exec.Command(bunPath, "--version").Output(); err == nil {
			version = strings.TrimSpace(string(v))
		}
	}

	fmt.Fprintln(out, "JavaScript runtime (Bun; runs agent bridges, browser tools and scripts):")
	fmt.Fprintf(out, "  1) Let Tandem download & manage Bun (v%s)\n", config.DefaultManagedBunVersion)
	if detected {
		if version != "" {
			fmt.Fprintf(out, "  2) Use the detected Bun at %s (v%s)\n", bunPath, version)
		} else {
			fmt.Fprintf(out, "  2) Use the detected Bun at %s\n", bunPath)
		}
	} else {
		fmt.Fprintln(out, "  2) Use `bun` from PATH at runtime (none detected right now)")
	}

	def := "1"
	if existing.Mode == "system" {
		def = "2"
	}

	choice := func(pick string) config.BunSettings {
		if pick == "1" {
			return config.BunSettings{Mode: "managed", Version: config.DefaultManagedBunVersion}
		}
		cmd := bunPath
		if cmd == "" {
			cmd = "bun"
		}
		return config.BunSettings{Mode: "system", Command: cmd}
	}

	if atEOF {
		return choice(def), nil
	}

	for {
		answer, err := ask(r, out, "Choose", def)
		if err != nil && !errors.Is(err, io.EOF) {
			return config.BunSettings{}, err
		}
		switch answer {
		case "1", "2":
			return choice(answer), nil
		default:
			fmt.Fprintf(out, "  %q is not a valid choice, enter 1 or 2.\n", answer)
			if errors.Is(err, io.EOF) {
				return choice(def), nil
			}
		}
	}
}

func offerServiceInstall(r *bufio.Reader, out io.Writer, home string, settings config.Settings) error {
	answer, err := ask(r, out, "Install and enable the tandem systemd --user service now? [y/N]", "N")
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	answer = strings.ToLower(strings.TrimSpace(answer))
	if answer != "y" && answer != "yes" {
		return nil
	}

	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable path: %w", err)
	}

	bunBinDir := ""
	switch settings.Bun.Mode {
	case "system":
		if cmd := settings.Bun.Command; cmd != "" && cmd != "bun" {
			if abs, lookErr := exec.LookPath(cmd); lookErr == nil {
				bunBinDir = filepath.Dir(abs)
			} else if filepath.IsAbs(cmd) {
				bunBinDir = filepath.Dir(cmd)
			}
		} else if abs, lookErr := exec.LookPath("bun"); lookErr == nil {
			bunBinDir = filepath.Dir(abs)
		}
	default:
		bunBinDir = filepath.Join(home, "bun")
	}

	unit := unitFile(exePath, home, bunBinDir)

	configDir, err := os.UserConfigDir()
	if err != nil {
		return fmt.Errorf("resolve user config dir: %w", err)
	}
	unitDir := filepath.Join(configDir, "systemd", "user")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", unitDir, err)
	}
	unitPath := filepath.Join(unitDir, "tandem.service")
	if err := os.WriteFile(unitPath, []byte(unit), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", unitPath, err)
	}
	fmt.Fprintf(out, "Wrote %s\n", unitPath)

	if err := runSystemctl(out, "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("daemon-reload: %w", err)
	}
	if err := runSystemctl(out, "--user", "enable", "--now", "tandem.service"); err != nil {
		return fmt.Errorf("enable --now: %w", err)
	}

	fmt.Fprintln(out, "\nThe tandem service is installed and running.")
	fmt.Fprintln(out, "  Check status:  systemctl --user status tandem.service")
	fmt.Fprintln(out, "  Follow logs:   journalctl --user -u tandem -f")
	fmt.Fprintln(out, "  To keep it running without an active login session, run:")
	fmt.Fprintln(out, "    loginctl enable-linger $USER")
	return nil
}

func runSystemctl(out io.Writer, args ...string) error {
	cmd := exec.Command("systemctl", args...)
	cmd.Stdout = out
	cmd.Stderr = out
	return cmd.Run()
}

// unitFile renders the tandem.service systemd unit for a Tandem executable at
// exePath, running with workdir as its working directory (used as TANDEM_HOME
// so relative state lands in the operator's chosen home), and with
// bunBinDir (if non-empty) prepended to PATH so agent processes find Bun.
func unitFile(exePath, workdir, bunBinDir string) string {
	path := "/usr/local/bin:/usr/bin:/bin"
	if bunBinDir != "" {
		path = bunBinDir + ":" + path
	}
	return fmt.Sprintf(`[Unit]
Description=Tandem agent orchestration daemon
After=network.target

[Service]
Type=simple
ExecStart=%s
WorkingDirectory=%s
Environment=TANDEM_HOME=%s
Environment=PATH=%s
Restart=always
RestartSec=5
# One agent's runaway command hitting the memory limit must not take the
# daemon, and every other session, down with it: kill only the offender.
OOMPolicy=continue

[Install]
WantedBy=default.target
`, exePath, workdir, workdir, path)
}
