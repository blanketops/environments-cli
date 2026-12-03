/*
Copyright 2026 The BlanketOps Authors.
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package cmd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/joho/godotenv"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/keyvault/azsecrets"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
	"github.com/hashicorp/vault/api"
	"golang.org/x/crypto/ssh"
)

// loadDotEnv loads .env file from current dir or home dir if present.
// Does not override existing environment variables.
func loadDotEnv() {
	// Try current directory first
	if err := godotenv.Load(); err == nil {
		return
	}
	// Try home directory
	home, err := os.UserHomeDir()
	if err == nil {
		_ = godotenv.Load(filepath.Join(home, ".env"))
	}
}

// isEncryptedPrivateKey reports whether raw is a passphrase-protected SSH
// private key. Headless build/CI consumers cannot decrypt such keys, so
// bootstrapping one into a secret store yields silent "Permission denied
// (publickey)" clone failures.
func isEncryptedPrivateKey(raw []byte) bool {
	_, err := ssh.ParseRawPrivateKey(raw)
	var missing *ssh.PassphraseMissingError
	return errors.As(err, &missing)
}

// SecretSet represents the canonical set of BlanketOps secrets that must exist
// for the Environments operator to function. Each provider implementation
// creates these same logical secrets using provider-native naming conventions.
type SecretSet struct {
	GitSSHPrivateKey      string
	GitSSHPublicKey       string
	GitKnownHosts         string
	RegistryConfig        string
	GitHubWebhookSecret   string
	GitHubAPIToken        string
	CrossplaneGitHubToken string
}

// DefaultSecretSet returns the standard BlanketOps secret set with values
// sourced from the local environment (~/.ssh, etc.) and placeholders for
// secrets that must be provided by the user.
func DefaultSecretSet() (*SecretSet, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("get home dir: %w", err)
	}

	privPath := envOr("BOPS_SSH_PRIVATE_KEY_FILE", filepath.Join(home, ".ssh", "id_ed25519"))
	pubPath := envOr("BOPS_SSH_PUBLIC_KEY_FILE", filepath.Join(home, ".ssh", "id_ed25519.pub"))

	sshPrivateKey, err := os.ReadFile(privPath)
	if err != nil {
		return nil, fmt.Errorf("read ssh private key %s: %w", privPath, err)
	}
	if isEncryptedPrivateKey(sshPrivateKey) {
		return nil, fmt.Errorf("ssh private key %s is passphrase-encrypted; build/CI consumers cannot decrypt it. Provide a passphrase-less key via BOPS_SSH_PRIVATE_KEY_FILE", privPath)
	}

	sshPublicKey, err := os.ReadFile(pubPath)
	if err != nil {
		return nil, fmt.Errorf("read ssh public key %s: %w", pubPath, err)
	}

	knownHosts := sshKeyscan("github.com")

	return &SecretSet{
		GitSSHPrivateKey:      string(sshPrivateKey),
		GitSSHPublicKey:       string(sshPublicKey),
		GitKnownHosts:         knownHosts,
		RegistryConfig:        registryConfigFromEnv(),
		GitHubWebhookSecret:   envOr("BOPS_GITHUB_WEBHOOK_SECRET", "<REPLACE_WITH_WEBHOOK_SECRET>"),
		GitHubAPIToken:        githubTokenWithFallback(),
		CrossplaneGitHubToken: githubTokenWithFallback(),
	}, nil
}

// githubTokenWithFallback returns the GitHub token from env var, docker config, or placeholder.
func githubTokenWithFallback() string {
	// 1. Env var (explicit override)
	if v := strings.TrimSpace(os.Getenv("BOPS_GITHUB_API_TOKEN")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("BOPS_CROSSPLANE_GITHUB_TOKEN")); v != "" {
		return v
	}
	// 2. Docker config.json (ghcr.io auth for blanketops)
	if token := githubTokenFromDockerConfig(); token != "" {
		return token
	}
	// 3. Env var fallbacks (legacy)
	if v := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("GH_PAT")); v != "" {
		return v
	}
	// 4. Placeholder
	return "<REPLACE_WITH_GITHUB_TOKEN>"
}

// envOr returns the trimmed value of env var key, or fallback when unset/empty.
func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// registryConfigFromEnv builds a Docker registry auth config from the
// environment. Precedence: BOPS_REGISTRY_CONFIG (full JSON) wins; otherwise
// BOPS_GHCR_USER + BOPS_GHCR_TOKEN (+ optional BOPS_REGISTRY_HOST, default
// ghcr.io) are assembled. Falls back to the placeholder when nothing is set.
func registryConfigFromEnv() string {
	if full := strings.TrimSpace(os.Getenv("BOPS_REGISTRY_CONFIG")); full != "" {
		return full
	}
	user := strings.TrimSpace(os.Getenv("BOPS_GHCR_USER"))
	token := strings.TrimSpace(os.Getenv("BOPS_GHCR_TOKEN"))
	if user == "" || token == "" {
		return placeholderRegistryConfig()
	}
	host := envOr("BOPS_REGISTRY_HOST", "ghcr.io")
	auth := base64.StdEncoding.EncodeToString([]byte(user + ":" + token))
	return fmt.Sprintf("{\"auths\":{%q:{\"username\":%q,\"password\":%q,\"auth\":%q}}}", host, user, token, auth)
}

// githubTokenFromDockerConfig extracts the GitHub token from ~/.docker/config.json
// for the ghcr.io registry. Returns empty string if not found.
func githubTokenFromDockerConfig() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	configPath := filepath.Join(home, ".docker", "config.json")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return ""
	}

	var config struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return ""
	}

	if authEntry, ok := config.Auths["ghcr.io"]; ok {
		decoded, err := base64.StdEncoding.DecodeString(authEntry.Auth)
		if err != nil {
			return ""
		}
		// Format is "username:token"
		parts := strings.SplitN(string(decoded), ":", 2)
		if len(parts) == 2 && parts[0] == "blanketops" {
			return parts[1]
		}
	}
	return ""
}

// isPlaceholder reports whether v is an unfilled placeholder value. Bootstrap
// routines must skip these so a dry run never clobbers real stored secrets.
func isPlaceholder(v string) bool {
	return strings.Contains(v, "<REPLACE_WITH_") || strings.Contains(v, "<USERNAME>:<TOKEN>") || strings.Contains(v, "<TOKEN>")
}

func sshKeyscan(host string) string {
	// Best effort; known_hosts is not strictly required for operation
	data, _ := execCommand("ssh-keyscan", host)
	return strings.TrimSpace(string(data))
}

func placeholderRegistryConfig() string {
	auth := base64.StdEncoding.EncodeToString([]byte("<USERNAME>:<TOKEN>"))
	return fmt.Sprintf("{\"auths\":{\"https://index.docker.io/v1/\":{\"auth\":\"%s\"}}}", auth)
}

// execCommand runs a command and returns stdout. Used for ssh-keyscan.
func execCommand(name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	return cmd.Output()
}

// ---------------------------------------------------------------------------
// Provider interface
// ---------------------------------------------------------------------------

// SecretBootstrapper defines the contract for bootstrapping BlanketOps secrets
// into a provider's secret store.
type SecretBootstrapper interface {
	// Bootstrap creates all BlanketOps secrets in the provider.
	Bootstrap(ctx context.Context, secrets *SecretSet) error
	// Verify lists the created secrets to confirm they exist.
	Verify(ctx context.Context) error
	// Preview returns a human-readable description of what operations would be performed.
	Preview(secrets *SecretSet) string
	// ProviderName returns the human-readable provider name.
	ProviderName() string
}

// ---------------------------------------------------------------------------
// AWS Secrets Manager
// ---------------------------------------------------------------------------

type AWSBootstrapper struct {
	client     *secretsmanager.Client
	region     string
	pathPrefix string
}

func NewAWSBootstrapper(ctx context.Context, region, pathPrefix string) (*AWSBootstrapper, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	return &AWSBootstrapper{
		client:     secretsmanager.NewFromConfig(cfg),
		region:     region,
		pathPrefix: strings.TrimPrefix(pathPrefix, "/"),
	}, nil
}

func (b *AWSBootstrapper) ProviderName() string { return "AWS Secrets Manager" }

func (b *AWSBootstrapper) fullName(name string) string {
	if b.pathPrefix == "" {
		return name
	}
	return fmt.Sprintf("%s/%s", b.pathPrefix, name)
}

func (b *AWSBootstrapper) createSecret(ctx context.Context, name, description, value string) error {
	fullName := b.fullName(name)
	_, err := b.client.CreateSecret(ctx, &secretsmanager.CreateSecretInput{
		Name:         aws.String(fullName),
		Description:  aws.String(description),
		SecretString: aws.String(value),
	})
	var alreadyExists *types.ResourceExistsException
	if errors.As(err, &alreadyExists) {
		// Update existing
		_, err = b.client.PutSecretValue(ctx, &secretsmanager.PutSecretValueInput{
			SecretId:     aws.String(fullName),
			SecretString: aws.String(value),
		})
	}
	return err
}

func (b *AWSBootstrapper) Bootstrap(ctx context.Context, s *SecretSet) error {
	fmt.Printf("Bootstrapping BlanketOps Environments secrets in %s (region: %s)\n", b.ProviderName(), b.region)

	secrets := []struct {
		name        string
		description string
		value       string
	}{
		{name: "environments/git/ssh-privatekey", description: "BlanketOps Environments git SSH private key for source cloning", value: s.GitSSHPrivateKey},
		{name: "environments/git/ssh-publickey", description: "BlanketOps  Environmentsgit SSH public key", value: s.GitSSHPublicKey},
		{name: "environments/git/known-hosts", description: "BlanketOps Environments git SSH known hosts (GitHub)", value: s.GitKnownHosts},
		{name: "environments/registry/config", description: "BlanketOps Environments Docker registry auth config", value: s.RegistryConfig},
		{name: "environments/github/webhook/secret", description: "BlanketOps Environments GitHub webhook HMAC secret", value: s.GitHubWebhookSecret},
		{name: "environments/github/api/token", description: "BlanketOps Environments GitHub API token for environments controller", value: s.GitHubAPIToken},
		{name: "environments/crossplane/github/token", description: "BlanketOps Environments Crossplane GitHub provider token", value: s.CrossplaneGitHubToken},
	}

	for _, sec := range secrets {
		fmt.Printf("  Creating %s...\n", b.fullName(sec.name))
		if err := b.createSecret(ctx, sec.name, sec.description, sec.value); err != nil {
			return fmt.Errorf("create secret %s: %w", sec.name, err)
		}
	}
	return nil
}

func (b *AWSBootstrapper) Verify(ctx context.Context) error {
	out, err := b.client.ListSecrets(ctx, &secretsmanager.ListSecretsInput{
		Filters: []types.Filter{{
			Key:    types.FilterNameStringType("begins-with"),
			Values: []string{b.fullName("")},
		}},
	})
	if err != nil {
		return err
	}
	fmt.Printf("Verified %d secrets under prefix %s\n", len(out.SecretList), b.fullName(""))
	for _, sec := range out.SecretList {
		fmt.Printf("  - %s\n", aws.ToString(sec.Name))
	}
	return nil
}

func (b *AWSBootstrapper) Preview(secrets *SecretSet) string {
	var lines []string
	lines = append(lines, fmt.Sprintf("Bootstrap preview for %s (region: %s)", b.ProviderName(), b.region))
	lines = append(lines, "")
	
	secs := []struct {
		name        string
		description string
		value       string
	}{
		{name: "environments/git/ssh-privatekey", description: "BlanketOps Environments git SSH private key for source cloning", value: secrets.GitSSHPrivateKey},
		{name: "environments/git/ssh-publickey", description: "BlanketOps Environments git SSH public key", value: secrets.GitSSHPublicKey},
		{name: "environments/git/known-hosts", description: "BlanketOps Environments git SSH known hosts (GitHub)", value: secrets.GitKnownHosts},
		{name: "environments/registry/config", description: "BlanketOps Environments Docker registry auth config", value: secrets.RegistryConfig},
		{name: "environments/github/webhook/secret", description: "BlanketOps Environments GitHub webhook HMAC secret", value: secrets.GitHubWebhookSecret},
		{name: "environments/github/api/token", description: "BlanketOps Environments GitHub API token for environments controller", value: secrets.GitHubAPIToken},
		{name: "environments/crossplane/github/token", description: "BlanketOps Environments Crossplane GitHub provider token", value: secrets.CrossplaneGitHubToken},
	}
	
	for _, sec := range secs {
		fullName := b.fullName(sec.name)
		if isPlaceholder(sec.value) {
			lines = append(lines, fmt.Sprintf("  ⏭  SKIP %s — %s (no real value provided)", fullName, sec.description))
		} else {
			lines = append(lines, fmt.Sprintf("  ✨  CREATE %s — %s", fullName, sec.description))
		}
	}
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------------------
// Azure Key Vault
// ---------------------------------------------------------------------------

type AzureBootstrapper struct {
	client   *azsecrets.Client
	vaultURL string
}

func NewAzureBootstrapper(ctx context.Context, vaultURL string) (*AzureBootstrapper, error) {
	cred, err := azidentity.NewDefaultAzureCredential(nil)
	if err != nil {
		return nil, fmt.Errorf("azure credential: %w", err)
	}
	client, err := azsecrets.NewClient(vaultURL, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("create keyvault client: %w", err)
	}
	return &AzureBootstrapper{client: client, vaultURL: vaultURL}, nil
}

func (b *AzureBootstrapper) ProviderName() string { return "Azure Key Vault" }

func (b *AzureBootstrapper) flatName(name string) string {
	return strings.ReplaceAll(name, "/", "--")
}

func (b *AzureBootstrapper) setSecret(ctx context.Context, name, value string) error {
	flatName := b.flatName(fmt.Sprintf("blanketops-environments--%s", name))
	_, err := b.client.SetSecret(ctx, flatName, azsecrets.SetSecretParameters{
		Value: &value,
	}, nil)
	return err
}

func (b *AzureBootstrapper) Bootstrap(ctx context.Context, s *SecretSet) error {
	fmt.Printf("Bootstrapping BlanketOps Environments secrets in %s\n", b.ProviderName())

	secrets := []struct {
		name  string
		value string
	}{
		{name: "environments--git--ssh-privatekey", value: s.GitSSHPrivateKey},
		{name: "environments--git--ssh-publickey", value: s.GitSSHPublicKey},
		{name: "environments--git--known-hosts", value: s.GitKnownHosts},
		{name: "environments--registry--config", value: s.RegistryConfig},
		{name: "environments--github--webhook--secret", value: s.GitHubWebhookSecret},
		{name: "environments--github--api--token", value: s.GitHubAPIToken},
		{name: "environments--crossplane--github--token", value: s.CrossplaneGitHubToken},
	}

	for _, sec := range secrets {
		fmt.Printf("  Creating %s...\n", sec.name)
		if err := b.setSecret(ctx, sec.name, sec.value); err != nil {
			return fmt.Errorf("set secret %s: %w", sec.name, err)
		}
	}
	return nil
}

func (b *AzureBootstrapper) Verify(ctx context.Context) error {
	pager := b.client.NewListSecretsPager(nil)
	fmt.Printf("Verified secrets in %s:\n", b.vaultURL)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return err
		}
		for _, sec := range page.Value {
			if sec.ID != nil {
				idStr := string(*sec.ID)
				if strings.Contains(idStr, "blanketops") {
					fmt.Printf("  - %s\n", idStr)
				}
			}
		}
	}
	return nil
}

func (b *AzureBootstrapper) Preview(secrets *SecretSet) string {
	var lines []string
	lines = append(lines, fmt.Sprintf("Bootstrap preview for %s", b.ProviderName()))
	lines = append(lines, "")

	secs := []struct {
		name  string
		value string
	}{
		{name: "environments--git--ssh-privatekey", value: secrets.GitSSHPrivateKey},
		{name: "environments--git--ssh-publickey", value: secrets.GitSSHPublicKey},
		{name: "environments--git--known-hosts", value: secrets.GitKnownHosts},
		{name: "environments--registry--config", value: secrets.RegistryConfig},
		{name: "environments--github--webhook--secret", value: secrets.GitHubWebhookSecret},
		{name: "environments--github--api--token", value: secrets.GitHubAPIToken},
		{name: "environments--crossplane--github--token", value: secrets.CrossplaneGitHubToken},
	}

	for _, sec := range secs {
		flatName := b.flatName(fmt.Sprintf("blanketops-environments--%s", sec.name))
		if isPlaceholder(sec.value) {
			lines = append(lines, fmt.Sprintf("  ⏭  SKIP %s (no real value provided)", flatName))
		} else {
			lines = append(lines, fmt.Sprintf("  ✨  CREATE %s", flatName))
		}
	}
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------------------
// GCP Secret Manager
// ---------------------------------------------------------------------------

type GCPBootstrapper struct {
	client    *secretmanager.Client
	projectID string
}

func NewGCPBootstrapper(ctx context.Context, projectID string) (*GCPBootstrapper, error) {
	// Use Application Default Credentials
	client, err := secretmanager.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("create secretmanager client: %w", err)
	}
	return &GCPBootstrapper{client: client, projectID: projectID}, nil
}

func (b *GCPBootstrapper) ProviderName() string { return "GCP Secret Manager" }

func (b *GCPBootstrapper) flatName(name string) string {
	return strings.ReplaceAll(name, "/", "_")
}

func (b *GCPBootstrapper) createSecret(ctx context.Context, name, value string) error {
	flatName := b.flatName(fmt.Sprintf("blanketops_environments_%s", name))
	req := &secretmanagerpb.CreateSecretRequest{
		Parent:   fmt.Sprintf("projects/%s", b.projectID),
		SecretId: flatName,
		Secret: &secretmanagerpb.Secret{
			Replication: &secretmanagerpb.Replication{
				Replication: &secretmanagerpb.Replication_Automatic_{
					Automatic: &secretmanagerpb.Replication_Automatic{},
				},
			},
		},
	}
	secret, err := b.client.CreateSecret(ctx, req)
	if err != nil {
		// If exists, add version
		if strings.Contains(err.Error(), "already exists") {
			secret = &secretmanagerpb.Secret{Name: fmt.Sprintf("projects/%s/secrets/%s", b.projectID, flatName)}
		} else {
			return err
		}
	}
	_, err = b.client.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{
		Parent: secret.Name,
		Payload: &secretmanagerpb.SecretPayload{
			Data: []byte(value),
		},
	})
	return err
}

func (b *GCPBootstrapper) Bootstrap(ctx context.Context, s *SecretSet) error {
	fmt.Printf("Bootstrapping BlanketOps Environments secrets in %s (project: %s)\n", b.ProviderName(), b.projectID)

	secrets := []struct {
		name  string
		value string
	}{
		{name: "git_ssh-privatekey", value: s.GitSSHPrivateKey},
		{name: "git_ssh-publickey", value: s.GitSSHPublicKey},
		{name: "git_known-hosts", value: s.GitKnownHosts},
		{name: "registry_config", value: s.RegistryConfig},
		{name: "github_webhook_secret", value: s.GitHubWebhookSecret},
		{name: "github_api_token", value: s.GitHubAPIToken},
		{name: "crossplane_github_token", value: s.CrossplaneGitHubToken},
	}

	for _, sec := range secrets {
		fmt.Printf("  Creating %s...\n", b.flatName(fmt.Sprintf("blanketops_environments_%s", sec.name)))
		if err := b.createSecret(ctx, sec.name, sec.value); err != nil {
			return fmt.Errorf("create secret %s: %w", sec.name, err)
		}
	}
	return nil
}

func (b *GCPBootstrapper) Verify(ctx context.Context) error {
	req := &secretmanagerpb.ListSecretsRequest{
		Parent: fmt.Sprintf("projects/%s", b.projectID),
		Filter: "name:blanketops",
	}
	it := b.client.ListSecrets(ctx, req)
	fmt.Printf("Verified secrets in %s:\n", b.projectID)
	for {
		secret, err := it.Next()
		if err != nil {
			break
		}
		fmt.Printf("  - %s\n", secret.Name)
	}
	return nil
}

func (b *GCPBootstrapper) Preview(secrets *SecretSet) string {
	var lines []string
	lines = append(lines, fmt.Sprintf("Bootstrap preview for %s (project: %s)", b.ProviderName(), b.projectID))
	lines = append(lines, "")

	secs := []struct {
		name  string
		value string
	}{
		{name: "git_ssh-privatekey", value: secrets.GitSSHPrivateKey},
		{name: "git_ssh-publickey", value: secrets.GitSSHPublicKey},
		{name: "git_known-hosts", value: secrets.GitKnownHosts},
		{name: "registry_config", value: secrets.RegistryConfig},
		{name: "github_webhook_secret", value: secrets.GitHubWebhookSecret},
		{name: "github_api_token", value: secrets.GitHubAPIToken},
		{name: "crossplane_github_token", value: secrets.CrossplaneGitHubToken},
	}

	for _, sec := range secs {
		flatName := b.flatName(fmt.Sprintf("blanketops_environments_%s", sec.name))
		if isPlaceholder(sec.value) {
			lines = append(lines, fmt.Sprintf("  ⏭  SKIP %s (no real value provided)", flatName))
		} else {
			lines = append(lines, fmt.Sprintf("  ✨  CREATE %s", flatName))
		}
	}
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------------------
// HashiCorp Vault
// ---------------------------------------------------------------------------

type VaultBootstrapper struct {
	client *api.Client
	mount  string
}

func NewVaultBootstrapper(addr, token, mount string) (*VaultBootstrapper, error) {
	config := api.DefaultConfig()
	config.Address = addr
	client, err := api.NewClient(config)
	if err != nil {
		return nil, fmt.Errorf("create vault client: %w", err)
	}
	client.SetToken(token)
	return &VaultBootstrapper{client: client, mount: mount}, nil
}

func (b *VaultBootstrapper) ProviderName() string { return "HashiCorp Vault" }

func (b *VaultBootstrapper) writeSecret(ctx context.Context, path, key, value string) error {
	fullPath := fmt.Sprintf("%s/data/%s", strings.TrimPrefix(b.mount, "/"), path)
	data := map[string]interface{}{"data": map[string]interface{}{key: value}}
	_, err := b.client.Logical().Write(fullPath, data)
	return err
}

func (b *VaultBootstrapper) Bootstrap(ctx context.Context, s *SecretSet) error {
	fmt.Printf("Bootstrapping BlanketOps Environments secrets in %s\n", b.ProviderName())

	secrets := []struct {
		path  string
		key   string
		value string
	}{
		{path: "blanketops/environments/git/ssh-privatekey", key: "value", value: s.GitSSHPrivateKey},
		{path: "blanketops/environments/git/ssh-publickey", key: "value", value: s.GitSSHPublicKey},
		{path: "blanketops/environments/git/known-hosts", key: "value", value: s.GitKnownHosts},
		{path: "blanketops/environments/registry/config", key: "value", value: s.RegistryConfig},
		{path: "blanketops/environments/github/webhook/secret", key: "value", value: s.GitHubWebhookSecret},
		{path: "blanketops/environments/github/api/token", key: "value", value: s.GitHubAPIToken},
		{path: "blanketops/environments/crossplane/github/token", key: "token", value: s.CrossplaneGitHubToken},
	}

	for _, sec := range secrets {
		if isPlaceholder(sec.value) {
			fmt.Printf("  Skipping %s (no real value provided — leaving any existing value untouched)\n", sec.path)
			continue
		}
		fmt.Printf("  Creating %s...\n", sec.path)
		if err := b.writeSecret(ctx, sec.path, sec.key, sec.value); err != nil {
			return fmt.Errorf("write secret %s: %w", sec.path, err)
		}
	}
	return nil
}

func (b *VaultBootstrapper) Verify(ctx context.Context) error {
	fullPath := fmt.Sprintf("%s/metadata", strings.TrimPrefix(b.mount, "/"))
	secret, err := b.client.Logical().List(fullPath)
	if err != nil {
		return err
	}
	if secret == nil || secret.Data == nil {
		fmt.Println("No secrets found")
		return nil
	}
	keys, ok := secret.Data["keys"].([]interface{})
	if !ok {
		return nil
	}
	fmt.Printf("Verified secrets in %s:\n", b.mount)
	for _, k := range keys {
		fmt.Printf("  - %s\n", k)
	}
	return nil
}

func (b *VaultBootstrapper) Preview(secrets *SecretSet) string {
	var lines []string
	lines = append(lines, fmt.Sprintf("Bootstrap preview for %s (mount: %s)", b.ProviderName(), b.mount))
	lines = append(lines, "")

	secs := []struct {
		path  string
		value string
	}{
		{path: "blanketops/environments/git/ssh-privatekey", value: secrets.GitSSHPrivateKey},
		{path: "blanketops/environments/git/ssh-publickey", value: secrets.GitSSHPublicKey},
		{path: "blanketops/environments/git/known-hosts", value: secrets.GitKnownHosts},
		{path: "blanketops/environments/registry/config", value: secrets.RegistryConfig},
		{path: "blanketops/environments/github/webhook/secret", value: secrets.GitHubWebhookSecret},
		{path: "blanketops/environments/github/api/token", value: secrets.GitHubAPIToken},
		{path: "blanketops/environments/crossplane/github/token", value: secrets.CrossplaneGitHubToken},
	}

	for _, sec := range secs {
		if isPlaceholder(sec.value) {
			lines = append(lines, fmt.Sprintf("  ⏭  SKIP %s (no real value provided)", sec.path))
		} else {
			lines = append(lines, fmt.Sprintf("  ✨  CREATE %s", sec.path))
		}
	}
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------------------
// CLI command wiring (called from main.go)
// ---------------------------------------------------------------------------

func SecretsBootstrap(ctx context.Context, provider string, args []string, dryRun, skipConfirm bool) error {
	// Load .env file for air-gapped local development
	loadDotEnv()

	var bootstrapper SecretBootstrapper
	var err error

	switch provider {
	case "aws":
		if len(args) < 1 {
			return errors.New("usage: bops-env secrets bootstrap aws <region> [path-prefix]")
		}
		region := args[0]
		pathPrefix := "/blanketops"
		if len(args) >= 2 {
			pathPrefix = args[1]
		}
		bootstrapper, err = NewAWSBootstrapper(ctx, region, pathPrefix)
	case "azure":
		if len(args) < 1 {
			return errors.New("usage: bops-env secrets bootstrap azure <vault-url>")
		}
		bootstrapper, err = NewAzureBootstrapper(ctx, args[0])
	case "gcp":
		if len(args) < 1 {
			return errors.New("usage: bops-env secrets bootstrap gcp <project-id>")
		}
		bootstrapper, err = NewGCPBootstrapper(ctx, args[0])
	case "vault":
		if len(args) < 2 {
			return errors.New("usage: bops-env secrets bootstrap vault <addr> <token> [mount]")
		}
		mount := "secret"
		if len(args) >= 3 {
			mount = args[2]
		}
		bootstrapper, err = NewVaultBootstrapper(args[0], args[1], mount)
	default:
		return fmt.Errorf("unknown provider: %s (supported: aws, azure, gcp, vault)", provider)
	}

	if err != nil {
		return fmt.Errorf("create %s bootstrapper: %w", provider, err)
	}

	secrets, err := DefaultSecretSet()
	if err != nil {
		return fmt.Errorf("prepare secret set: %w", err)
	}

	// Show preview of operations
	preview := bootstrapper.Preview(secrets)
	fmt.Println(preview)

	if dryRun {
		fmt.Println("\n🔍 Dry run complete — no changes made.")
		return nil
	}

	// Ask for confirmation unless --yes flag is provided
	if !skipConfirm {
		fmt.Print("\nProceed with bootstrap? [y/N]: ")
		var response string
		fmt.Scanln(&response)
		response = strings.ToLower(strings.TrimSpace(response))
		if response != "y" && response != "yes" {
			fmt.Println("Aborted.")
			return nil
		}
	}

	if err := bootstrapper.Bootstrap(ctx, secrets); err != nil {
		return fmt.Errorf("bootstrap failed: %w", err)
	}

	fmt.Println("\n✅ Bootstrap complete!")
	return bootstrapper.Verify(ctx)
}

func SecretsVerify(ctx context.Context, provider string, args []string) error {
	loadDotEnv()

	var bootstrapper SecretBootstrapper
	var err error

	switch provider {
	case "aws":
		if len(args) < 1 {
			return errors.New("usage: bops-env secrets verify aws <region> [path-prefix]")
		}
		region := args[0]
		pathPrefix := "/blanketops"
		if len(args) >= 2 {
			pathPrefix = args[1]
		}
		bootstrapper, err = NewAWSBootstrapper(ctx, region, pathPrefix)
	case "azure":
		if len(args) < 1 {
			return errors.New("usage: bops-env secrets verify azure <vault-url>")
		}
		bootstrapper, err = NewAzureBootstrapper(ctx, args[0])
	case "gcp":
		if len(args) < 1 {
			return errors.New("usage: bops-env secrets verify gcp <project-id>")
		}
		bootstrapper, err = NewGCPBootstrapper(ctx, args[0])
	case "vault":
		if len(args) < 2 {
			return errors.New("usage: bops-env secrets verify vault <addr> <token> [mount]")
		}
		mount := "secret"
		if len(args) >= 3 {
			mount = args[2]
		}
		bootstrapper, err = NewVaultBootstrapper(args[0], args[1], mount)
	default:
		return fmt.Errorf("unknown provider: %s", provider)
	}

	if err != nil {
		return fmt.Errorf("create %s bootstrapper: %w", provider, err)
	}

	return bootstrapper.Verify(ctx)
}
