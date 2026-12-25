// Package openstackclient wraps the gophercloud SDK behind a narrow Client
// interface covering just the compute, image and network calls the plugin
// needs, so the provider can be unit tested without a live OpenStack cloud.
package openstackclient

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/go-viper/mapstructure/v2"
	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/gophercloud/gophercloud/v2/openstack/config"
	"github.com/gophercloud/gophercloud/v2/openstack/config/clouds"
	"github.com/gophercloud/gophercloud/v2/openstack/identity/v3/tokens"
	"github.com/gophercloud/gophercloud/v2/openstack/image/v2/images"
	netextensions "github.com/gophercloud/gophercloud/v2/openstack/networking/v2/extensions"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/extensions/attributestags"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/ports"
	"github.com/gophercloud/gophercloud/v2/openstack/utils"
	osClient "github.com/gophercloud/utils/v2/client"
)

// AuthConfig supplies OpenStack credentials and endpoint selection. It is
// implemented by CloudConfig (clouds.yaml) and EnvCloudConfig (OS_* variables).
type AuthConfig interface {
	Parse() (gophercloud.AuthOptions, gophercloud.EndpointOpts, *tls.Config, error)
	HTTPOpts() (debug bool, computeAPIVersion string)
}

// CloudOpts holds provider-client options that are independent of how
// credentials were sourced.
type CloudOpts struct {
	AllowReauth bool `envDefault:"true"`
}

// CloudConfig selects a named cloud from a clouds.yaml file. Each field may
// also be supplied through its OS_* environment variable.
type CloudConfig struct {
	ClientConfigFile string `json:"client-config-file" env:"OS_CLIENT_CONFIG_FILE"`
	Cloud            string `json:"cloud" env:"OS_CLOUD"`
	RegionName       string `json:"region-name" env:"OS_REGION_NAME"`
	EndpointType     string `json:"endpoint-type" env:"OS_ENDPOINT_TYPE"`
	Debug            bool   `json:"debug" env:"OS_DEBUG"`
	// Deliberately no envDefault. env.Parse applies an envDefault by
	// *overwriting* whatever the field already holds, and New calls it
	// after the caller has populated this struct — so an envDefault here
	// silently discarded the operator's nova_microversion whenever
	// OS_COMPUTE_API_VERSION was unset, which is to say almost always.
	// The default is applied in HTTPOpts instead, where it can only fill
	// in a value nobody supplied.
	ComputeAPIVersion string `json:"compute-api-version" env:"OS_COMPUTE_API_VERSION"`
}

// EnvCloudConfig authenticates from OS_* environment variables. If Cloud is
// set it defers to the embedded CloudConfig (clouds.yaml) and only overrides
// the project scope — unless FromEnv says otherwise.
type EnvCloudConfig struct {
	CloudConfig `embed:"" yaml:",inline"`

	// FromEnv authenticates from the variables below even when a cloud
	// name is set.
	//
	// Without it a cloud name always wins, and a cloud name is easy to
	// have without meaning to: Cloud carries an env tag of its own, so
	// OS_CLOUD in the runner's environment reaches the same field the
	// configuration file does. Credentials injected as OS_USERNAME and
	// OS_PASSWORD were then read, parsed, and quietly not used.
	FromEnv bool `json:"auth-from-env"`

	AuthURL string `json:"auth-url" env:"OS_AUTH_URL"`

	// Token is a Keystone token obtained elsewhere — the environment
	// equivalent of a clouds.yaml entry's auth.token. gophercloud reads
	// OS_TOKEN nowhere itself, so without this field the variable is
	// ignored and Init fails asking for a username instead.
	//
	// A token cannot be renewed into a longer-lived one: Keystone gives a
	// token issued from a token the original's expiry. Authenticating this
	// way therefore turns re-authentication off — see NewProviderClient.
	Token string `json:"token" env:"OS_TOKEN"`

	// CACertFile, ClientCertFile, ClientKeyFile and Insecure mirror what
	// gophercloud's clouds.yaml reader already does with these variables
	// (the clouds package's computeTLSConfig reads OS_CACERT, OS_CERT and
	// OS_KEY ahead of the file's own keys). Without them the very same
	// OS_CACERT was honoured or ignored depending on nothing but which
	// credential source the runner happened to use.
	CACertFile     string `json:"cacert" env:"OS_CACERT"`
	ClientCertFile string `json:"cert" env:"OS_CERT"`
	ClientKeyFile  string `json:"key" env:"OS_KEY"`
	Insecure       bool   `json:"insecure" env:"OS_INSECURE"`

	Username                    string `json:"username" env:"OS_USERNAME"`
	UserID                      string `json:"user-id" env:"OS_USER_ID"`
	Password                    string `json:"password" env:"OS_PASSWORD"`
	Passcode                    string `json:"passcode" env:"OS_PASSCODE"`
	ProjectName                 string `json:"project-name" env:"OS_PROJECT_NAME"`
	ProjectID                   string `json:"project-id" env:"OS_PROJECT_ID"`
	UserDomainName              string `json:"user-domain-name" env:"OS_USER_DOMAIN_NAME"`
	UserDomainID                string `json:"user-domain-id" env:"OS_USER_DOMAIN_ID"`
	ApplicationCredentialID     string `json:"application-credential-id" env:"OS_APPLICATION_CREDENTIAL_ID"`
	ApplicationCredentialName   string `json:"application-credential-name" env:"OS_APPLICATION_CREDENTIAL_NAME"`
	ApplicationCredentialSecret string `json:"application-credential-secret" env:"OS_APPLICATION_CREDENTIAL_SECRET"`
}

// ImageProperties holds the Glance image properties the plugin uses to decide
// how to connect to an instance.
//
// See also: https://docs.openstack.org/glance/latest/admin/useful-image-properties.html
type ImageProperties struct {
	// Architecture that must be supported by the hypervisor.
	Architecture string `json:"architecture,omitempty" mapstructure:"architecture,omitempty"`

	// OSType is the operating system installed on the image.
	OSType string `json:"os_type,omitempty" mapstructure:"os_type,omitempty"`

	// OSDistro is the common name of the operating system distribution in lowercase
	OSDistro string `json:"os_distro,omitempty" mapstructure:"os_distro,omitempty"`

	// OSVersion is the operating system version as specified by the distributor.
	OSVersion string `json:"os_version,omitempty" mapstructure:"os_version,omitempty"`

	// OSAdminUser is the default admin user name for the operating system
	OSAdminUser string `json:"os_admin_user,omitempty" mapstructure:"os_admin_user,omitempty"`
}

// Client is the subset of the OpenStack API the plugin depends on. Keeping it
// an interface is what lets provider tests run against a fake.
type Client interface {
	GetImageProperties(ctx context.Context, imageRef string) (*ImageProperties, error)
	GetImageByName(ctx context.Context, imageName string) (string, *ImageProperties, error)
	GetImageByMetadata(ctx context.Context, imageIDMetadataKey string) (string, *ImageProperties, error)
	GetFlavorByName(ctx context.Context, flavorName string) (string, error)
	ShowServerConsoleOutput(ctx context.Context, serverID string) (string, error)
	GetServer(ctx context.Context, serverID string) (*servers.Server, error)
	ListServers(ctx context.Context) ([]servers.Server, error)
	CreateServer(ctx context.Context, spec servers.CreateOptsBuilder, hintOpts servers.SchedulerHintOptsBuilder) (*servers.Server, error)
	DeleteServer(ctx context.Context, serverID string) error
	CreatePort(ctx context.Context, networkID, subnetID, name, description string, tags, securityGroups []string) (*ports.Port, error)
	DeletePort(ctx context.Context, portID string) error
	ListPortsByDeviceID(ctx context.Context, deviceID string) ([]ports.Port, error)
	ListPortsByTags(ctx context.Context, tags []string) ([]ports.Port, error)
	ListPortsByDescription(ctx context.Context, description string) ([]ports.Port, error)
	ListPortsByName(ctx context.Context, name string) ([]ports.Port, error)
	SupportsPortTags(ctx context.Context) (bool, error)
	EnsureTokenValidFor(ctx context.Context, minValidity time.Duration) error
	CanRenewToken() bool
	TokenValidFor() (time.Duration, bool)
}

type client struct {
	provider *gophercloud.ProviderClient
	compute  *gophercloud.ServiceClient
	image    *gophercloud.ServiceClient
	network  *gophercloud.ServiceClient

	// lastAuth is the Unix-nanosecond timestamp of the most recent renewal
	// this client performed, so EnsureTokenValidFor can tell a token it just
	// fetched from one that has been in use for a while.
	//
	// Zero until the first renewal, deliberately: see tokenFreshnessWindow.
	lastAuth atomic.Int64
}

// New authenticates against OpenStack and returns a Client backed by the
// compute, image and network service endpoints.
func New(ctx context.Context, authConfig AuthConfig, cloudOpts *CloudOpts) (Client, error) {
	if cloudOpts == nil {
		cloudOpts = &CloudOpts{}
	}

	var err error
	err = env.Parse(cloudOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to parse cloudOpts: %w", err)
	}

	err = env.Parse(authConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to parse authConfig: %w", err)
	}

	providerClient, endpointOps, err := NewProviderClient(ctx, authConfig, cloudOpts)
	if err != nil {
		return nil, err
	}

	computeClient, err := NewComputeClient(ctx, providerClient, endpointOps, authConfig)
	if err != nil {
		return nil, err
	}

	imageClient, err := openstack.NewImageV2(providerClient, endpointOps)
	if err != nil {
		return nil, err
	}

	networkClient, err := openstack.NewNetworkV2(providerClient, endpointOps)
	if err != nil {
		return nil, err
	}

	c := &client{
		provider: providerClient,
		compute:  computeClient,
		image:    imageClient,
		network:  networkClient,
	}

	// lastAuth stays at zero on purpose, so the first create renews rather
	// than trusting the token this authentication happened to produce. See
	// tokenFreshnessWindow.

	return c, nil
}

// AlwaysRenewToken is the minValidity that renews the Keystone token before
// every request rather than only when it is close to expiring. No real token
// can offer this much remaining life, so the validity check can never be
// satisfied and always falls through to a renewal.
const AlwaysRenewToken = time.Duration(math.MaxInt64)

// tokenFreshnessWindow bounds how often a minValidity expressed as a
// duration may renew.
//
// It guards one case, and it is a misconfiguration: a cloud whose tokens are
// shorter-lived than the configured token_min_validity. There the expiry
// check is unsatisfiable — the replacement token is too short the moment it
// arrives — so every single call would fetch another one. Renewing at most
// once a minute turns a Keystone hammer into a slow drip while the operator
// acts on the warning Init prints.
//
// It deliberately does not cover AlwaysRenewToken. That setting is
// documented as a freshly issued token for every create, which is the whole
// reason to choose it, and Increase creates serially — so a window here
// would hand every VM in a scale-up but the first a token already up to a
// minute into its life. One Keystone call per VM created is nothing beside
// booting the VM.
//
// It also counts only renewals this client performed, and deliberately not
// the authentication in New. New is in no position to promise a freshly
// issued token: pointed at a token-based clouds.yaml entry, or at OS_TOKEN,
// gophercloud adopts a token someone else obtained, with whatever life is
// left on it. Recording that as fresh would let the request most likely to
// fall inside this window — the first after a restart — go out on a token
// about to expire, which is the exact failure EnsureTokenValidFor exists to
// prevent.
const tokenFreshnessWindow = time.Minute

// tokenRenewalTimeout bounds one proactive renewal. Running out of time is
// a failure like any other: over a token that still works it is deferred and
// the request goes ahead on what it has, and only over an expired one does
// it stop the caller.
const tokenRenewalTimeout = 15 * time.Second

// EnsureTokenValidFor re-authenticates unless the current Keystone token is
// known to have at least minValidity left, so the caller can hand Nova a
// token that outlives the work it triggers.
//
// gophercloud already renews the token reactively: AllowReauth makes it retry
// once on a 401. That covers every call the plugin makes itself, because the
// plugin sees the 401. It does not cover POST /servers, where Nova keeps the
// caller's token and reuses it minutes later — on the compute node, to create
// the root volume in Cinder. That request is Nova's, so its 401 surfaces as a
// failed build, not as an error gophercloud can retry. The only lever the
// client has is which token it hands over.
//
// A minValidity of zero disables the check and restores the purely reactive
// behaviour; AlwaysRenewToken renews before every call.
//
// One renewal is bounded by tokenRenewalTimeout, whatever deadline the
// caller's context carries — which for a create is none.
//
// A renewal that fails while the token in hand is still valid returns an
// error wrapping ErrRenewalDeferred. Callers should log that and carry on:
// renewing early is an optimisation, and refusing to proceed on a token that
// works would make every request depend on Keystone being reachable at that
// exact moment, which is a worse failure mode than the one this guards.
func (c *client) EnsureTokenValidFor(ctx context.Context, minValidity time.Duration) error {
	if minValidity <= 0 || !c.needsRenewal(minValidity) {
		return nil
	}

	// Bounded on top of whatever the caller brought. Renewal runs on the
	// context of the call it is protecting, and for a create that is the
	// provisioner's, which has no deadline at all — so a Keystone that
	// accepts the connection and goes quiet would stall every create
	// behind it. openStackRequestTimeout is the backstop; this is tighter
	// because AlwaysRenewToken renews once per instance, and a scale-up of
	// ten should not spend ten backstops learning Keystone is sick.
	renewCtx, cancel := context.WithTimeout(ctx, tokenRenewalTimeout)
	defer cancel()

	// Passing the current token makes this a no-op if another goroutine
	// renewed in the meantime; gophercloud serialises concurrent callers on
	// its own reauth lock.
	if err := c.provider.Reauthenticate(renewCtx, c.provider.Token()); err != nil {
		if expiresAt, ok := c.tokenExpiresAt(); ok && time.Until(expiresAt) > 0 {
			return fmt.Errorf("%w: %w", ErrRenewalDeferred, err)
		}

		return fmt.Errorf("failed to renew the Keystone token before the request: %w", err)
	}

	c.lastAuth.Store(time.Now().UnixNano())

	return nil
}

// ErrRenewalDeferred marks a renewal failure the caller can safely ignore:
// the token already held has not expired, so the request can go ahead on it
// exactly as it would have before proactive renewal existed.
var ErrRenewalDeferred = errors.New("could not renew the Keystone token, but the current one is still valid")

// CanRenewToken reports whether proactive renewal is possible at all.
//
// gophercloud only installs a ReauthFunc when AuthOptions.CanReauth() is
// true, which is false for TOTP passcode authentication, and NewProviderClient
// additionally withholds it from a pre-issued token, whose renewal could never
// buy any validity. Without a ReauthFunc, ProviderClient.Reauthenticate
// succeeds without doing anything — so this has to be checked up front rather
// than discovered as a silent no-op on every create.
func (c *client) CanRenewToken() bool {
	return c.provider.ReauthFunc != nil
}

// TokenValidFor reports how much life the current token has left. The second
// return is false when that cannot be determined.
func (c *client) TokenValidFor() (time.Duration, bool) {
	expiresAt, ok := c.tokenExpiresAt()
	if !ok {
		return 0, false
	}

	return time.Until(expiresAt), true
}

func (c *client) needsRenewal(minValidity time.Duration) bool {
	if !c.CanRenewToken() {
		// Reauthenticate would return success without renewing, and
		// stamping lastAuth off the back of that would record an
		// authentication that never happened. Init warns about this.
		return false
	}

	if minValidity == AlwaysRenewToken {
		// Before the freshness window, not after it: "always" means every
		// create gets a token issued for it, and a scale-up runs several
		// creates through here inside a minute.
		return true
	}

	if time.Since(time.Unix(0, c.lastAuth.Load())) < tokenFreshnessWindow {
		return false
	}

	expiresAt, ok := c.tokenExpiresAt()
	if !ok {
		// No expiry to reason about — an unrecognised auth result, or a
		// token set by hand. Renewing on every call would be worse than
		// leaving gophercloud's 401 retry to do its job. An operator who
		// wants that anyway can ask for AlwaysRenewToken, handled above.
		return false
	}

	return time.Until(expiresAt) < minValidity
}

// tokenExpiresAt reports when the token currently held by the provider client
// stops being accepted. The second return is false when that cannot be
// determined, which is the case for Keystone v2 and for any auth path that
// does not record a v3 token result.
func (c *client) tokenExpiresAt() (time.Time, bool) {
	// Not a type switch on tokens.CreateResult: Keystone v3 records the
	// result as either CreateResult or GetResult depending on the auth
	// path, and both carry ExtractToken through the same embedded type.
	result, ok := c.provider.GetAuthResult().(interface {
		ExtractToken() (*tokens.Token, error)
	})
	if !ok {
		return time.Time{}, false
	}

	token, err := result.ExtractToken()
	if err != nil || token.ExpiresAt.IsZero() {
		return time.Time{}, false
	}

	return token.ExpiresAt, true
}

// DefaultComputeAPIVersion is the Nova microversion negotiated when neither
// the plugin config nor OS_COMPUTE_API_VERSION names one. It has to be a
// real version: gophercloud's RequireMicroversion cannot parse "" and fails
// Init outright.
const DefaultComputeAPIVersion = "2.79"

// HTTPOpts reports the debug flag and the Nova microversion to negotiate.
//
// Precedence is OS_COMPUTE_API_VERSION, then the plugin's
// nova_microversion, then DefaultComputeAPIVersion.
func (cloudConfig *CloudConfig) HTTPOpts() (debug bool, computeAPIVersion string) {
	return cloudConfig.Debug, cmp.Or(cloudConfig.ComputeAPIVersion, DefaultComputeAPIVersion)
}

// Parse resolves credentials and endpoint options from the selected cloud in
// clouds.yaml, applying any region or endpoint-type override.
func (cloudConfig *CloudConfig) Parse() (gophercloud.AuthOptions, gophercloud.EndpointOpts, *tls.Config, error) {
	parseOpts := []clouds.ParseOption{clouds.WithCloudName(cloudConfig.Cloud)}
	if cloudConfig.ClientConfigFile != "" {
		parseOpts = append(parseOpts, clouds.WithLocations(cloudConfig.ClientConfigFile))
	}

	authOptions, endpointOpts, tlsCfg, err := clouds.Parse(parseOpts...)
	if err != nil {
		return gophercloud.AuthOptions{}, gophercloud.EndpointOpts{}, nil, fmt.Errorf("failed to parse clouds.yaml: %w", err)
	}

	if cloudConfig.RegionName != "" {
		endpointOpts.Region = cloudConfig.RegionName
	}
	if cloudConfig.EndpointType != "" {
		endpointOpts.Availability = gophercloud.Availability(cloudConfig.EndpointType)
	}

	return authOptions, endpointOpts, tlsCfg, nil
}

// Parse resolves credentials from OS_* environment variables, or from
// clouds.yaml when a cloud name is set and FromEnv does not override it.
func (envCloudConfig *EnvCloudConfig) Parse() (gophercloud.AuthOptions, gophercloud.EndpointOpts, *tls.Config, error) {
	if envCloudConfig.Cloud != "" && !envCloudConfig.FromEnv {
		authOptions, endpointOpts, tlsCfg, err := envCloudConfig.CloudConfig.Parse()
		if err != nil {
			return gophercloud.AuthOptions{}, gophercloud.EndpointOpts{}, nil, err
		}

		if envCloudConfig.ProjectName != "" {
			authOptions.TenantName = envCloudConfig.ProjectName
			authOptions.TenantID = ""
		}
		if envCloudConfig.ProjectID != "" {
			authOptions.TenantID = envCloudConfig.ProjectID
			authOptions.TenantName = ""
		}

		return authOptions, endpointOpts, tlsCfg, nil
	}

	tlsCfg, err := envCloudConfig.tlsConfig()
	if err != nil {
		return gophercloud.AuthOptions{}, gophercloud.EndpointOpts{}, nil, err
	}

	authOptions := gophercloud.AuthOptions{
		IdentityEndpoint:            envCloudConfig.AuthURL,
		TokenID:                     envCloudConfig.Token,
		UserID:                      envCloudConfig.UserID,
		Username:                    envCloudConfig.Username,
		Password:                    envCloudConfig.Password,
		Passcode:                    envCloudConfig.Passcode,
		TenantID:                    envCloudConfig.ProjectID,
		TenantName:                  envCloudConfig.ProjectName,
		DomainID:                    envCloudConfig.UserDomainID,
		DomainName:                  envCloudConfig.UserDomainName,
		ApplicationCredentialID:     envCloudConfig.ApplicationCredentialID,
		ApplicationCredentialName:   envCloudConfig.ApplicationCredentialName,
		ApplicationCredentialSecret: envCloudConfig.ApplicationCredentialSecret,
	}

	endpointOpts := gophercloud.EndpointOpts{
		Region:       envCloudConfig.RegionName,
		Availability: gophercloud.Availability(envCloudConfig.EndpointType),
	}

	return authOptions, endpointOpts, tlsCfg, nil
}

// tlsConfig builds the TLS configuration for the environment path, or nil
// when none of its variables are set — which leaves the transport exactly as
// it was before this existed, on the system trust store.
//
// This is a reimplementation rather than a call into gophercloud because
// computeTLSConfig is unexported and reachable only through clouds.Parse,
// which needs a clouds.yaml file to read. The behaviour it mirrors: a CA
// bundle replaces the system roots, a client certificate needs its key and
// vice versa, and OS_INSECURE stands in for the file's verify key.
func (envCloudConfig *EnvCloudConfig) tlsConfig() (*tls.Config, error) {
	if envCloudConfig.CACertFile == "" && envCloudConfig.ClientCertFile == "" &&
		envCloudConfig.ClientKeyFile == "" && !envCloudConfig.Insecure {
		return nil, nil
	}

	// InsecureSkipVerify is the operator asking for it by name, through the
	// same variable python-openstackclient reads and in place of the verify
	// key a clouds.yaml entry would carry.
	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: envCloudConfig.Insecure,
	}

	if envCloudConfig.CACertFile != "" {
		caCertPath, err := resolveTilde(envCloudConfig.CACertFile)
		if err != nil {
			return nil, err
		}

		caCert, err := os.ReadFile(caCertPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read OS_CACERT: %w", err)
		}

		caCertPool := x509.NewCertPool()
		if !caCertPool.AppendCertsFromPEM(bytes.TrimSpace(caCert)) {
			return nil, fmt.Errorf("failed to parse the CA certificate from %q", caCertPath)
		}

		tlsCfg.RootCAs = caCertPool
	}

	switch {
	case envCloudConfig.ClientCertFile != "" && envCloudConfig.ClientKeyFile == "":
		return nil, errors.New("OS_CERT is set but OS_KEY is missing")

	case envCloudConfig.ClientCertFile == "" && envCloudConfig.ClientKeyFile != "":
		return nil, errors.New("OS_KEY is set but OS_CERT is missing")

	case envCloudConfig.ClientCertFile != "":
		cert, err := loadKeyPair(envCloudConfig.ClientCertFile, envCloudConfig.ClientKeyFile)
		if err != nil {
			return nil, err
		}

		tlsCfg.Certificates = []tls.Certificate{cert}
	}

	return tlsCfg, nil
}

func loadKeyPair(certFile, keyFile string) (tls.Certificate, error) {
	certPath, err := resolveTilde(certFile)
	if err != nil {
		return tls.Certificate{}, err
	}

	keyPath, err := resolveTilde(keyFile)
	if err != nil {
		return tls.Certificate{}, err
	}

	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("failed to load the client certificate from OS_CERT/OS_KEY: %w", err)
	}

	return cert, nil
}

// resolveTilde expands a leading ~/ the way gophercloud's clouds.yaml reader
// does, so a path that works in one credential source works in the other.
func resolveTilde(p string) (string, error) {
	after, found := strings.CutPrefix(p, "~/")
	if !found {
		return p, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to resolve the home directory in %q: %w", p, err)
	}

	return filepath.Join(home, after), nil
}

// openStackRequestTimeout is the ceiling on any single OpenStack API call.
//
// Nothing this plugin does streams or uploads: every request is a small JSON
// call a healthy cloud answers in well under a second. The timeout is for
// the unhealthy case — an endpoint that accepts the connection and then
// never answers, which without this hangs the caller until the OS gives up
// on the socket. That matters more here than in most clients, because
// fleeting drives Init, reconcile, provision and Decrease from one goroutine
// on a context it builds with context.Background: a single stuck call stops
// the group scaling at all, and no deadline anywhere above will end it.
//
// A minute is far longer than any call here needs and short enough to be a
// backstop rather than an outage, so a loaded cloud taking its time over a
// create is never mistaken for a dead one. Paths that should give up sooner
// say so themselves.
const openStackRequestTimeout = time.Minute

// NewHTTPClient builds the HTTP client used for all OpenStack API calls,
// applying the TLS configuration from clouds.yaml and wrapping the transport
// so gophercloud's request logging is available.
func NewHTTPClient(tlsCfg *tls.Config) http.Client {
	// http.DefaultTransport is always *http.Transport in the standard
	// library, but it is a package-level var that any imported package can
	// reassign. Fall back to a fresh transport rather than panicking inside
	// a long-running runner process.
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		base = new(http.Transport)
	}

	transport := base.Clone()
	if tlsCfg != nil {
		transport.TLSClientConfig = tlsCfg
	}

	return http.Client{
		Transport: &osClient.RoundTripper{Rt: transport},
		Timeout:   openStackRequestTimeout,
	}
}

// NewProviderClient authenticates and returns the shared provider client all
// service clients are derived from.
//
// Re-authentication is switched off for a pre-issued token (clouds.yaml's
// auth.token, or OS_TOKEN). gophercloud would install a ReauthFunc for one —
// AuthOptions.CanReauth only refuses TOTP passcodes — and it would work, in
// the sense of returning a token: Keystone accepts a token as an auth method.
// What it will not do is return a longer-lived one, because a token issued
// from a token inherits the original's expiry. So every renewal is a round
// trip that cannot achieve anything, and the default token_min_validity of
// "always" would make one of those per instance created. Refusing here is
// also what makes CanRenewToken report the truth, so Init says so out loud
// instead of leaving it to be inferred from a create that failed.
func NewProviderClient(ctx context.Context, authConfig AuthConfig, cloudOpts *CloudOpts) (*gophercloud.ProviderClient, gophercloud.EndpointOpts, error) {
	authOptions, endpointOpts, tlsCfg, err := authConfig.Parse()
	if err != nil {
		return nil, gophercloud.EndpointOpts{}, err
	}

	httpClient := NewHTTPClient(tlsCfg)
	authOptions.AllowReauth = cloudOpts.AllowReauth && authOptions.TokenID == ""

	providerClient, err := config.NewProviderClient(ctx, authOptions, config.WithHTTPClient(httpClient))
	if err != nil {
		return nil, gophercloud.EndpointOpts{}, err
	}

	return providerClient, endpointOpts, nil
}

// NewComputeClient returns a Nova client pinned to the configured
// microversion, which the plugin needs for tags and block device mappings.
func NewComputeClient(ctx context.Context, providerClient *gophercloud.ProviderClient, endpointOps gophercloud.EndpointOpts, authConfig AuthConfig) (*gophercloud.ServiceClient, error) {
	_, computeAPIVersion := authConfig.HTTPOpts()

	computeClient, err := openstack.NewComputeV2(providerClient, endpointOps)
	if err != nil {
		return &gophercloud.ServiceClient{}, err
	}

	_computeClient, err := utils.RequireMicroversion(ctx, *computeClient, computeAPIVersion)
	if err != nil {
		return &gophercloud.ServiceClient{}, err
	}

	return &_computeClient, err
}

func (c *client) GetImageProperties(ctx context.Context, imageRef string) (*ImageProperties, error) {
	image, err := images.Get(ctx, c.image, imageRef).Extract()
	if err != nil {
		return nil, fmt.Errorf("failed to get image %s: %w", imageRef, err)
	}

	out := new(ImageProperties)
	err = mapstructure.Decode(image.Properties, out)
	if err != nil {
		return nil, fmt.Errorf("failed to parse properties: %w", err)
	}

	return out, nil
}

func (c *client) GetImageByName(ctx context.Context, imageName string) (string, *ImageProperties, error) {
	page, err := images.List(c.image, images.ListOpts{Name: imageName}).AllPages(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("failed to list images: %w", err)
	}

	imgs, err := images.ExtractImages(page)
	if err != nil {
		return "", nil, fmt.Errorf("failed to parse images: %w", err)
	}

	if len(imgs) == 0 {
		err = gophercloud.ErrResourceNotFound{Name: imageName, ResourceType: "image"}
		return "", nil, err
	} else if len(imgs) > 1 {
		err = gophercloud.ErrMultipleResourcesFound{Name: imageName, Count: len(imgs), ResourceType: "image"}
		return "", nil, err
	}

	out := new(ImageProperties)
	err = mapstructure.Decode(imgs[0].Properties, out)
	if err != nil {
		return "", nil, fmt.Errorf("failed to parse properties: %w", err)
	}

	return imgs[0].ID, out, nil
}

func (c *client) GetImageByMetadata(ctx context.Context, imageRefMetadataKey string) (string, *ImageProperties, error) {
	http := http.Client{Timeout: 10 * time.Second}
	response, err := http.Get("http://169.254.169.254/openstack/latest/meta_data.json")
	if err != nil {
		return "", nil, fmt.Errorf("failed to query metadata service: %w", err)
	}
	defer func() { _ = response.Body.Close() }()

	var metadata struct {
		Meta map[string]string `json:"meta,omitempty"`
	}
	err = json.NewDecoder(response.Body).Decode(&metadata)
	if err != nil {
		return "", nil, fmt.Errorf("failed to decode metadata json: %w", err)
	}

	imageID, ok := metadata.Meta[imageRefMetadataKey]
	if !ok {
		return "", nil, fmt.Errorf("the metadata does not contain an entry with the name: %s", imageRefMetadataKey)
	}

	image, err := images.Get(ctx, c.image, imageID).Extract()
	if err != nil {
		return "", nil, fmt.Errorf("failed to parse image: %w", err)
	}

	out := new(ImageProperties)
	err = mapstructure.Decode(image.Properties, out)
	if err != nil {
		return "", nil, fmt.Errorf("failed to parse properties: %w", err)
	}

	return image.ID, out, nil
}

func (c *client) GetFlavorByName(ctx context.Context, flavorName string) (string, error) {
	page, err := flavors.ListDetail(c.compute, flavors.ListOpts{AccessType: flavors.PublicAccess}).AllPages(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to list flavors: %w", err)
	}

	flvs, err := flavors.ExtractFlavors(page)
	if err != nil {
		return "", fmt.Errorf("failed to parse flavors: %w", err)
	}

	flvs = slices.DeleteFunc(flvs, func(flv flavors.Flavor) bool {
		return flv.Name != flavorName
	})

	if len(flvs) == 0 {
		err = gophercloud.ErrResourceNotFound{Name: flavorName, ResourceType: "flavor"}
		return "", err
	} else if len(flvs) > 1 {
		err = gophercloud.ErrMultipleResourcesFound{Name: flavorName, Count: len(flvs), ResourceType: "flavor"}
		return "", err
	}

	return flvs[0].ID, nil
}

func (c *client) ShowServerConsoleOutput(ctx context.Context, serverID string) (string, error) {
	return servers.ShowConsoleOutput(ctx, c.compute, serverID, servers.ShowConsoleOutputOpts{
		Length: 100,
	}).Extract()
}

func (c *client) GetServer(ctx context.Context, serverID string) (*servers.Server, error) {
	return servers.Get(ctx, c.compute, serverID).Extract()
}

func (c *client) ListServers(ctx context.Context) ([]servers.Server, error) {
	page, err := servers.List(c.compute, nil).AllPages(ctx)
	if err != nil {
		return nil, fmt.Errorf("server listing error: %w", err)
	}

	allServers, err := servers.ExtractServers(page)
	if err != nil {
		return nil, fmt.Errorf("server listing extract error: %w", err)
	}

	return allServers, nil
}

func (c *client) CreateServer(ctx context.Context, spec servers.CreateOptsBuilder, hintOpts servers.SchedulerHintOptsBuilder) (*servers.Server, error) {
	return servers.Create(ctx, c.compute, spec, hintOpts).Extract()
}

func (c *client) DeleteServer(ctx context.Context, serverID string) error {
	return servers.Delete(ctx, c.compute, serverID).ExtractErr()
}

// portTagCleanupTimeout bounds the compensating delete of a port that could
// not be tagged. It runs on a context detached from the caller's, so it needs
// a deadline of its own.
const portTagCleanupTimeout = 15 * time.Second

// ErrPortTagsForbidden marks a cloud that implements port tags but will not
// let this account write them.
//
// SupportsPortTags cannot rule that out. The extension list says what
// Neutron implements; policy says who may use it, and only the first write
// finds out which. Without this the two are indistinguishable, and a tenant
// allowed to create and delete ports but not tag them would create a port,
// fail to tag it, delete it again and fail the scale-up — on every attempt,
// with nothing saying why.
//
// It is a permanent answer, so a caller that sees it should stop tagging
// rather than retry the tag — but only once ErrUntaggedPortLeft says the
// port this attempt made is gone.
var ErrPortTagsForbidden = errors.New("this account is not allowed to set tags on ports")

// ErrUntaggedPortLeft marks an error whose port is still in Neutron,
// untagged, because the compensating delete failed too.
//
// It is the state, not the cause: whatever the create or the tag write did,
// there is now a port holding an address that carries no proof of ownership,
// so the orphan sweep will never reclaim it. That matters most alongside
// ErrPortTagsForbidden, where the caller's answer is to switch tagging off —
// and switching it off is what retires the only mechanism that could still
// have collected this port. A caller that sees both must refuse the
// downgrade and report the cleanup failure instead.
var ErrUntaggedPortLeft = errors.New("an untagged port was left behind in neutron")

// deletePortIfPresent removes portID, counting a port Neutron says is
// already gone as removed. It backs the compensating deletes below, which
// care only that nothing is left behind — and a 404 answers that.
func (c *client) deletePortIfPresent(ctx context.Context, portID string) error {
	err := c.DeletePort(ctx, portID)
	if gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
		return nil
	}

	return err
}

// portCreateRecoveryTimeout bounds the search for a port a failed create may
// have made anyway. Like portTagCleanupTimeout it runs detached from the
// caller's context, so it needs a deadline of its own.
const portCreateRecoveryTimeout = 15 * time.Second

// recoverLostPort removes the port a failed create may nonetheless have
// left in Neutron, and returns the error the caller should see.
//
// POST /ports can fail after Neutron has already made the port: the response
// is lost to a timeout, a dropped connection, a proxy in between. The plugin
// never learns the ID, so it can neither tag the port nor delete it — and an
// untagged port is one the orphan sweep can never prove it owns, so it would
// hold an address in the subnet until someone removed it by hand.
//
// The name is what makes it recoverable. Every port the plugin pre-creates
// is named for the instance's creation token, generated once per create and
// never reused, so a port with this name was made by this call and by no
// other. Neutron matches names exactly server-side, so the search is one
// listing on a path that has already failed.
//
// Only an untagged, unattached port is removed. A tagged one belongs to a
// create that got far enough for the sweep to reclaim it; an attached one is
// in use, whatever its name says.
//
// One case stays out of reach: a port Neutron materialises after this has
// already looked. It keeps the plugin's description, so Init still counts it
// among the ports needing manual cleanup.
func (c *client) recoverLostPort(ctx context.Context, name string, createErr error) error {
	// Deliberately not the caller's context, for the same reason the tag
	// cleanup below is not: a create that failed because ctx was cancelled
	// is exactly the case worth recovering, and reusing it would guarantee
	// the search never leaves the process.
	recoverCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), portCreateRecoveryTimeout)
	defer cancel()

	candidates, err := c.ListPortsByName(recoverCtx, name)
	if err != nil {
		return fmt.Errorf(
			"failed to create port (%w), and looking for one the create may have left behind failed too: %w",
			createErr, err)
	}

	for _, p := range candidates {
		if len(p.Tags) > 0 || p.DeviceID != "" {
			continue
		}

		if delErr := c.deletePortIfPresent(recoverCtx, p.ID); delErr != nil {
			return fmt.Errorf(
				"%w: failed to create port (%w), and removing the untagged port %s the create left behind failed too — delete it by hand: %w",
				ErrUntaggedPortLeft, createErr, p.ID, delErr)
		}
	}

	return createErr
}

// CreatePort creates a port on subnetID and stamps the plugin's ownership
// onto it. Neutron has no way to set tags in the create call, so they go on
// in a second request — and a port that could not be tagged is deleted again
// rather than left behind: ownership is what the orphan sweep proves before
// it deletes anything, so an untagged port would leak forever.
//
// The same holds when the create itself fails: it may still have made the
// port, so the failure path goes looking for it by name. Either this returns
// a tagged port, or it leaves nothing behind — see recoverLostPort.
func (c *client) CreatePort(ctx context.Context, networkID, subnetID, name, description string, tags, securityGroups []string) (*ports.Port, error) {
	opts := ports.CreateOpts{
		NetworkID: networkID,
		// The name records which instance the port was pre-created for, so
		// the orphan sweep can tell a port whose server no longer exists
		// from one whose server has simply not bound it yet. Neutron port
		// names are free-form and need not be unique.
		Name:        name,
		Description: description,
		FixedIPs: []ports.IP{
			{SubnetID: subnetID},
		},
	}
	// Nova only applies server_spec.security_groups to ports it creates
	// itself. When the plugin pre-creates a port (subnet_id flow), the
	// security groups must be attached at port-creation time, otherwise
	// the worker boots with just the tenant default and the configured
	// groups are silently ignored.
	if len(securityGroups) > 0 {
		sg := make([]string, len(securityGroups))
		copy(sg, securityGroups)
		opts.SecurityGroups = &sg
	}
	port, err := ports.Create(ctx, c.network, opts).Extract()
	if err != nil {
		return nil, c.recoverLostPort(ctx, name, err)
	}

	if len(tags) == 0 {
		return port, nil
	}

	if _, tagErr := attributestags.ReplaceAll(ctx, c.network, "ports", port.ID,
		attributestags.ReplaceAllOpts{Tags: tags}).Extract(); tagErr != nil {
		err := fmt.Errorf("failed to tag port %s: %w", port.ID, tagErr)

		// A refusal is not a failure to retry: it will be the same answer
		// every time, so the caller is told what kind of answer it is.
		if gophercloud.ResponseCodeIs(tagErr, http.StatusForbidden) ||
			gophercloud.ResponseCodeIs(tagErr, http.StatusUnauthorized) {
			err = fmt.Errorf("%w: %w", ErrPortTagsForbidden, err)
		}

		// Deliberately not the caller's context. The likeliest reason
		// tagging failed at all is that ctx was cancelled or timed out
		// between the two requests, and reusing it here would guarantee the
		// compensating delete never leaves the process — stranding exactly
		// the untagged port this branch exists to remove.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), portTagCleanupTimeout)
		defer cancel()

		if delErr := c.deletePortIfPresent(cleanupCtx, port.ID); delErr != nil {
			return nil, fmt.Errorf("%w: %w, and removing the untagged port failed too — delete it by hand: %w",
				ErrUntaggedPortLeft, err, delErr)
		}

		return nil, err
	}

	port.Tags = tags

	return port, nil
}

// SupportsPortTags reports whether the cloud can tag ports at all. Ports
// gained tags through the tag-ext extension and moved to the generic
// standard-attr-tag one, so either alias will do.
func (c *client) SupportsPortTags(ctx context.Context) (bool, error) {
	for _, alias := range []string{"standard-attr-tag", "tag-ext"} {
		_, err := netextensions.Get(ctx, c.network, alias).Extract()
		switch {
		case err == nil:
			return true, nil

		case gophercloud.ResponseCodeIs(err, http.StatusNotFound):
			continue

		default:
			return false, err
		}
	}

	return false, nil
}

func (c *client) DeletePort(ctx context.Context, portID string) error {
	return ports.Delete(ctx, c.network, portID).ExtractErr()
}

func (c *client) ListPortsByDeviceID(ctx context.Context, deviceID string) ([]ports.Port, error) {
	return c.listPorts(ctx, ports.ListOpts{DeviceID: deviceID})
}

// ListPortsByTags returns every port in the project carrying all of tags.
// Neutron ANDs a comma-separated tags filter server-side, so this stays cheap
// in a project with many ports, and a port that comes back has provably been
// stamped by this plugin — nothing else writes these tags.
//
// The comma is the filter's only delimiter and it has no escape, so a tag
// containing one can be written but never matched. Callers are responsible
// for not producing such a tag; the plugin rejects one at Init.
func (c *client) ListPortsByTags(ctx context.Context, tags []string) ([]ports.Port, error) {
	return c.listPorts(ctx, ports.ListOpts{Tags: strings.Join(tags, ",")})
}

// ListPortsByDescription returns every port in the project whose description
// matches exactly. Used only to count the untagged ports older versions left
// behind — a description is not proof of anything, so nothing is deleted on
// the strength of it.
func (c *client) ListPortsByDescription(ctx context.Context, description string) ([]ports.Port, error) {
	return c.listPorts(ctx, ports.ListOpts{Description: description})
}

// ListPortsByName returns every port in the project whose name matches
// exactly. The plugin names each port it pre-creates for the instance's
// creation token, so this finds the one port a given create made — see
// recoverLostPort.
func (c *client) ListPortsByName(ctx context.Context, name string) ([]ports.Port, error) {
	return c.listPorts(ctx, ports.ListOpts{Name: name})
}

func (c *client) listPorts(ctx context.Context, opts ports.ListOpts) ([]ports.Port, error) {
	page, err := ports.List(c.network, opts).AllPages(ctx)
	if err != nil {
		return nil, fmt.Errorf("port listing error: %w", err)
	}

	allPorts, err := ports.ExtractPorts(page)
	if err != nil {
		return nil, fmt.Errorf("port listing extract error: %w", err)
	}

	return allPorts, nil
}
