// Package config loads and validates the two configuration layers: the host
// config (what may be deployed and where) and the per-project .quayside.yaml
// (how it is deployed).
package config

// Host is the host configuration, normally ~/.config/quayside/config.yaml.
type Host struct {
	StateDir         string `yaml:"state_dir"`
	BuildConcurrency int    `yaml:"build_concurrency"`
	// BuildxKeepStorage caps the buildx build cache kept by prune, in the
	// syntax of `docker buildx prune --keep-storage` ("10GB", "500mb").
	BuildxKeepStorage string `yaml:"buildx_keep_storage"`
	// Prune turns the housekeeping steps on or off. Both default to on.
	Prune         PruneConfig             `yaml:"prune"`
	AgeKeyFile    string                  `yaml:"age_key_file"`
	Listen        Listen                  `yaml:"listen"`
	PollInterval  Duration                `yaml:"poll_interval"`
	SecretSources map[string]SecretSource `yaml:"secret_sources"`
	Projects      map[string]Project      `yaml:"projects"`

	// Forge is the forge API, for the CI gate and for commit statuses.
	Forge Forge `yaml:"forge"`
}

// PruneConfig selects which housekeeping steps run after each deploy and on
// `quayside prune`. Turn them off on a host whose images or build caches
// quayside does not own.
type PruneConfig struct {
	Images bool `yaml:"images"`
	Buildx bool `yaml:"buildx"`
}

// Listen configures the webhook listener (v0.2).
type Listen struct {
	Addr string `yaml:"addr"`
}

// Forge types.
const (
	ForgeForgejo = "forgejo"
	ForgeGitea   = "gitea"
	ForgeGitHub  = "github"
)

// Forge is the forge's API: quayside reads commit statuses through it (the CI
// gate) and, with Report, writes its own.
type Forge struct {
	Type string `yaml:"type"` // forgejo (default), gitea or github
	// URL is the forge's web root (https://git.example); for github, empty
	// means https://api.github.com.
	URL       string `yaml:"url"`
	TokenFile string `yaml:"token_file"`
	// Report posts a "quayside/deploy" commit status for every deploy; the
	// token then needs write access to the repositories.
	Report bool `yaml:"report"`
	// StatusURL is the dashboard's base URL, linked from the commit statuses.
	StatusURL string `yaml:"status_url"`
	// GateWait is how long a webhook deploy of a gated project waits for its
	// CI to finish (default 30m).
	GateWait Duration `yaml:"gate_wait"`
}

// Configured reports whether a forge API is set up.
func (f Forge) Configured() bool { return f.TokenFile != "" }

// Gate values of Project.Gate.
const GateCI = "ci"

// SecretSource is a separate repository that holds encrypted secrets.
type SecretSource struct {
	Repo string `yaml:"repo"`
	Path string `yaml:"path"`
}

// Project is one deployable project as declared by the host.
type Project struct {
	Repo              string   `yaml:"repo"`
	Path              string   `yaml:"path"`
	Branch            string   `yaml:"branch"`
	WebhookSecretFile string   `yaml:"webhook_secret_file"`
	// Gate "ci" makes the poller and the webhook deploy only commits whose
	// CI statuses on the forge are all green. Manual and SSH deploys are not
	// gated: whoever calls them decided.
	Gate string `yaml:"gate"`
	// ForgeRepo is "owner/name" on the forge; default: taken from Repo.
	ForgeRepo string `yaml:"forge_repo"`
	Secrets           []Secret `yaml:"secrets"`
}

// SecretSourceRepo is the reserved Secret.Source value that means "the
// project's own repository".
const SecretSourceRepo = "repo"

// Secret maps an encrypted file to a destination in the compose directory.
type Secret struct {
	Source string `yaml:"source"` // "repo" or a key of Host.SecretSources
	File   string `yaml:"file"`   // path inside the source
	Dest   string `yaml:"dest"`   // relative to the compose dir
	Mode   string `yaml:"mode"`   // octal string, default "0600"
	Owner  string `yaml:"owner"`  // optional, "user" or "user:group"
}

// ProjectFile is the per-project .quayside.yaml.
type ProjectFile struct {
	Compose  Compose  `yaml:"compose"`
	Health   Health   `yaml:"health"`
	Rollback Rollback `yaml:"rollback"`
	Hooks    Hooks    `yaml:"hooks"`

	// composeCandidates lists the compose files found in the compose dir when
	// compose.files is not set and more than one exists. Picking one of them
	// silently could deploy a development file, so validation rejects it.
	composeCandidates []string
}

// Compose says where the compose files are.
type Compose struct {
	Dir   string   `yaml:"dir"`
	Files []string `yaml:"files"`
}

// Health configures the health gate.
type Health struct {
	Timeout     Duration `yaml:"timeout"`
	StableAfter Duration `yaml:"stable_after"`
	MaxRestarts int      `yaml:"max_restarts"`
}

// Rollback configures image retention for rollbacks.
type Rollback struct {
	Keep int `yaml:"keep"`
}

// Hooks configures hook execution.
type Hooks struct {
	Timeout    Duration `yaml:"timeout"`
	LegacyBash string   `yaml:"legacy_bash"`
}
