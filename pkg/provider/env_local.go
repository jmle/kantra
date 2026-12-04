package provider

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"github.com/go-logr/logr"
	"github.com/konveyor-ecosystem/kantra/pkg/util"
	analyzerprovider "github.com/konveyor/analyzer-lsp/provider"
)

// Well-known subdirectory paths within the kantra installation directory.
// These must match the paths used by the kantra install/setup process.
const (
	rulesetsSubdir = "rulesets"
	jdtlsBinSubdir = "jdtls/bin/jdtls"
	fernflowerJar  = "fernflower.jar"
)

const javaBinaryProjectDirName = "java-project"

// Eclipse language server temporary directories created in the working
// directory during Java analysis. Cleaned up by Stop.
var eclipseLSDirs = []string{
	"org.eclipse.core.runtime",
	"org.eclipse.equinox.app",
	"org.eclipse.equinox.launcher",
	"org.eclipse.osgi",
}

// localEnvironment runs providers in-process on the host.
// Used for containerless (Java-only) analysis.
type localEnvironment struct {
	cfg       EnvironmentConfig
	log       logr.Logger
	configs   []analyzerprovider.Config
	nativeCmd *exec.Cmd
}

func newLocalEnvironment(cfg EnvironmentConfig) *localEnvironment {
	log := cfg.Log
	if log.GetSink() == nil {
		log = logr.Discard()
	}
	return &localEnvironment{
		cfg: cfg,
		log: log,
	}
}

// Start validates that the host has the required tools and kantra
// installation for containerless analysis.
//
// When ExternalOnly is set, Java-specific validation (mvn, java, JAVA_HOME,
// and Java bundles) is skipped entirely. Only builtin provider configs are
// generated; external provider configs are added later via overrides.
func (e *localEnvironment) Start(ctx context.Context) error {
	// validate input app is not the current dir
	// .metadata cannot initialize in the app root
	currentDir, err := os.Getwd()
	if err != nil {
		return err
	}
	if e.cfg.Input == currentDir {
		return fmt.Errorf("input path %s cannot be the current directory", e.cfg.Input)
	}

	if !e.cfg.ExternalOnly {
		if err := e.validateJavaPrerequisites(); err != nil {
			return err
		}
	}

	// validate .kantra directory and its contents
	if err := e.validateKantraDir(); err != nil {
		return err
	}

	// generate provider configs now that validation passed
	providers := AllLocalProviders
	if e.cfg.ExternalOnly {
		providers = []string{"builtin"}
	}
	e.configs = DefaultProviderConfig(ModeLocal, DefaultOptions{
		Providers:          providers,
		KantraDir:          e.cfg.KantraDir,
		Location:           e.cfg.Input,
		AnalysisMode:       e.cfg.AnalysisMode,
		DisableMavenSearch: e.cfg.DisableMavenSearch,
		MavenSettingsFile:  e.cfg.MavenSettingsFile,
		JvmMaxMem:          e.cfg.JvmMaxMem,
		ContextLines:       e.cfg.ContextLines,
		HTTPProxy:          e.cfg.HTTPProxy,
		HTTPSProxy:         e.cfg.HTTPSProxy,
		NoProxy:            e.cfg.NoProxy,
		JavaProvider:       e.cfg.JavaProvider,
	})

	if e.cfg.JavaProvider == "native" && !e.cfg.ExternalOnly {
		port, cmd, err := e.startNativeProvider(ctx)
		if err != nil {
			return err
		}
		e.nativeCmd = cmd
		for i := range e.configs {
			if e.configs[i].Name == util.JavaProvider {
				e.configs[i].Address = fmt.Sprintf("127.0.0.1:%d", port)
				e.configs[i].BinaryPath = ""
			}
		}
	}
	return nil
}

// validateJavaPrerequisites checks that mvn, java 17+, and JAVA_HOME
// are available on the host. Called only when Java analysis is needed.
func (e *localEnvironment) validateJavaPrerequisites() error {
	if e.cfg.JavaProvider != "native" {
		// validate mvn (only required for JDTLS provider; native embeds Aether directly)
		if _, err := exec.LookPath("mvn"); err != nil {
			return fmt.Errorf("%w cannot find requirement maven; ensure maven is installed", err)
		}
	}

	// validate java
	cmd := exec.Command("java", "-version")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w cannot execute required command java; ensure java is installed", err)
	}
	if strings.Contains(string(output), "openjdk") {
		re := regexp.MustCompile(`openjdk version "(.*?)"`)
		match := re.FindStringSubmatch(string(output))
		if len(match) < 2 {
			return fmt.Errorf("cannot parse openjdk version from output: %s", string(output))
		}
		jdkVersionStr := strings.Split(match[1], ".")
		jdkVersionInt, err := strconv.Atoi(jdkVersionStr[0])
		if err != nil {
			return fmt.Errorf("%w cannot parse java version", err)
		}
		if jdkVersionInt < 17 {
			return fmt.Errorf("cannot find requirement openjdk17+; ensure openjdk17+ is installed")
		}
	}
	if os.Getenv("JAVA_HOME") == "" {
		return fmt.Errorf("JAVA_HOME is not set; ensure JAVA_HOME is set")
	}
	return nil
}

// validateKantraDir checks that the kantra installation directory and
// its required contents exist. When ExternalOnly is set, only the base
// directory and rulesets (if default rulesets are enabled) are checked.
func (e *localEnvironment) validateKantraDir() error {
	kantraDir := e.cfg.KantraDir

	requiredPaths := []string{kantraDir}

	if e.cfg.EnableDefaultRulesets {
		requiredPaths = append(requiredPaths, filepath.Join(kantraDir, rulesetsSubdir))
	}

	if !e.cfg.ExternalOnly {
		if e.cfg.JavaProvider == "native" {
			requiredPaths = append(requiredPaths, filepath.Join(kantraDir, "java-native-provider.jar"))
		} else {
			// Java-specific paths only needed when running JDTLS Java provider
			requiredPaths = append(requiredPaths,
				filepath.Join(kantraDir, LocalJavaBundlePath),
				filepath.Join(kantraDir, jdtlsBinSubdir),
				filepath.Join(kantraDir, fernflowerJar),
			)
		}
	}

	for _, p := range requiredPaths {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			if p == kantraDir {
				return util.MissingKantraDirectory(kantraDir)
			}
			return util.MissingKantraPath(kantraDir, p)
		} else if err != nil {
			return err
		}
	}
	return nil
}

// Stop removes Eclipse language server temporary directories
// created during Java analysis.
func (e *localEnvironment) Stop(ctx context.Context) error {
	e.log.V(7).Info("removing language server dirs")
	for _, dir := range eclipseLSDirs {
		if err := os.RemoveAll(dir); err != nil {
			e.log.Error(err, "failed to delete temporary dir", "dir", dir)
			// continue cleanup even if one fails
		}
	}
	cleanLocalJavaBinaryProjectDirs(e.log, e.cfg.Input, e.cfg.IsFileInput)
	if e.nativeCmd != nil && e.nativeCmd.Process != nil {
		e.log.V(5).Info("stopping native Java provider process")
		_ = e.nativeCmd.Process.Kill()
		_ = e.nativeCmd.Wait()
		e.nativeCmd = nil
	}
	return nil
}

func (e *localEnvironment) startNativeProvider(ctx context.Context) (int, *exec.Cmd, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, nil, fmt.Errorf("failed to allocate port for native java provider: %w", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()

	javaHome := os.Getenv("JAVA_HOME")
	javaCmd := "java"
	if javaHome != "" {
		candidate := filepath.Join(javaHome, "bin", "java")
		if _, err := os.Stat(candidate); err == nil {
			javaCmd = candidate
		}
	}

	jarPath := filepath.Join(e.cfg.KantraDir, "java-native-provider.jar")
	args := []string{"-XX:+ExitOnOutOfMemoryError"}
	if e.cfg.JvmMaxMem != "" {
		args = append(args, "-Xmx"+e.cfg.JvmMaxMem)
	}

	if ver, err := getJavaMajorVersion(); err == nil && ver >= 21 {
		args = append(args, "-XX:+UseZGC", "-XX:+ZGenerational")
	}

	args = append(args, "-jar", jarPath, fmt.Sprintf("--port=%d", port))

	cmd := exec.CommandContext(ctx, javaCmd, args...)
	cmd.Dir = e.cfg.KantraDir
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	e.log.V(5).Info("starting native java provider", "command", javaCmd, "args", args)
	if err := cmd.Start(); err != nil {
		return 0, nil, fmt.Errorf("failed to start native java provider: %w (stderr: %s)", err, stderrBuf.String())
	}

	target := fmt.Sprintf("127.0.0.1:%d", port)
	deadline := time.Now().Add(30 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", target, 500*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			ready = true
			break
		}
		if cmd.ProcessState != nil && cmd.ProcessState.Exited() {
			return 0, nil, fmt.Errorf("native java provider exited unexpectedly with code %d: %s",
				cmd.ProcessState.ExitCode(), stderrBuf.String())
		}
		time.Sleep(200 * time.Millisecond)
	}

	if !ready {
		_ = cmd.Process.Kill()
		return 0, nil, fmt.Errorf("timed out waiting for native java provider on port %d: %s", port, stderrBuf.String())
	}

	return port, cmd, nil
}

func getJavaMajorVersion() (int, error) {
	cmd := exec.Command("java", "-version")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0, err
	}
	re := regexp.MustCompile(`version "(.*?)"`)
	match := re.FindStringSubmatch(string(out))
	if len(match) < 2 {
		return 0, fmt.Errorf("cannot parse java version")
	}
	parts := strings.Split(match[1], ".")
	return strconv.Atoi(parts[0])
}

func cleanLocalJavaBinaryProjectDirs(log logr.Logger, input string, isFileInput bool) {
	if !isFileInput {
		return
	}
	parent := filepath.Dir(input)
	entries, err := os.ReadDir(parent)
	if err != nil {
		log.V(1).Info("skipping java-project cleanup", "err", err)
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name != javaBinaryProjectDirName {
			continue
		}
		full := filepath.Join(parent, name)
		if err := os.RemoveAll(full); err != nil {
			log.Error(err, "failed to remove decompiled java project directory")
			continue
		}

	}
}

// ProviderConfigs returns ModeLocal provider configurations.
// Must be called after Start.
func (e *localEnvironment) ProviderConfigs() []analyzerprovider.Config {
	return e.configs
}

// Rules returns rule file/directory paths. For local mode, default
// rulesets are at kantraDir/rulesets on the host filesystem.
func (e *localEnvironment) Rules(userRules []string, enableDefaults bool) ([]string, error) {
	rules := make([]string, len(userRules))
	copy(rules, userRules)
	if enableDefaults {
		rulesetsPath := filepath.Join(e.cfg.KantraDir, rulesetsSubdir)
		rules = append(rules, rulesetsPath)
	}
	return rules, nil
}

// ExtraOptions returns no extra options for local mode.
// Path mappings and ignore-additional-builtin-configs are only
// relevant when providers run in containers.
func (e *localEnvironment) ExtraOptions(_ context.Context, _ bool) ExtraEnvironmentOptions {
	return ExtraEnvironmentOptions{}
}

// PostAnalysis is a no-op for local mode.
func (e *localEnvironment) PostAnalysis(_ context.Context) error {
	return nil
}
