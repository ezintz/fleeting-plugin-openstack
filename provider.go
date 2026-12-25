package fpoc

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ezintz/fleeting-plugin-openstack/internal/openstackclient"
	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/ports"
	"github.com/hashicorp/go-hclog"
	"github.com/jinzhu/copier"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

// MetadataKey is the Nova server metadata key that marks an instance as
// belonging to a particular instance group. Its value is InstanceGroup.Name,
// and it is how the plugin distinguishes its own workers from every other
// server in the project.
const MetadataKey = "fleeting-cluster"

// PortDescription is the prefix written to the description field of every
// Neutron port the plugin pre-creates for a networks[].subnet_id entry, so
// those ports can be identified and cleaned up when the instance is deleted.
//
// The description a port actually carries is portDescription(), which appends
// the instance group's name.
const PortDescription = "fleeting-plugin-openstack"

// portDescription is the human-readable marker written to the ports this
// group pre-creates. It carries the group name so an operator reading the
// port list in Horizon can see which group a port belongs to.
//
// It is not what ownership is decided on — see portTags. A description is
// free-form text anyone can write, including onto a port the plugin never
// made.
func (g *InstanceGroup) portDescription() string {
	return PortDescription + ":" + g.Name
}

// InstanceMetadataKey is the Nova server metadata key holding an instance's
// creation token, and — as "<key>:<token>" — the third tag on every port
// pre-created for that instance.
//
// It exists because the sweep needs to ask "does the instance this port was
// made for still exist?", and the server name cannot answer that. Names come
// from a counter that restarts with the process (see createInstance), so
// after a restart a fresh vm-1 would shield a leaked vm-1 port from an
// earlier incarnation for as long as it lived. A token is generated once per
// create and never reused, so the question has exactly one right answer
// forever.
//
// Writing it to server metadata rather than reading Nova's port bindings is
// what makes it usable before the port is bound: metadata is set in the same
// CreateServer call, whereas device_id only appears once the instance reaches
// a compute node — which is the entire window this has to cover.
const InstanceMetadataKey = "fleeting-instance"

// ImageMetadataKey is the Nova server metadata key holding the Glance
// reference the instance was booted from.
//
// It exists because ConnectInfo has to describe an instance that already
// exists, and the group's configuration describes the next one. When
// server_spec names its image indirectly — image_name, or
// image_ref_from_metadata — the image behind that name is expected to move:
// republishing a worker image under the same name is how a fleet is
// updated. Instances booted before the move keep running the old image, and
// its os_admin_user, protocol, os_type and architecture are what they still
// have to be contacted with.
//
// Nova's own srv.Image answers this for a server booted from an image, but
// it is empty for one booted from a volume — which is every instance when
// volume_size/volume_type is set. Writing the reference into metadata at
// create time covers both, and survives a restart of the plugin, which an
// in-process record would not.
const ImageMetadataKey = "fleeting-image"

// newInstanceToken returns an identifier that will never be handed out twice.
// 128 bits of randomness, hex-encoded: 32 characters, which leaves the
// InstanceMetadataKey tag comfortably inside Neutron's tag limit.
func newInstanceToken() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("failed to generate an instance token: %w", err)
	}

	return hex.EncodeToString(raw[:]), nil
}

// maxPortNameLength is Neutron's limit on a port name. A create that exceeds
// it is rejected outright.
const maxPortNameLength = 255

// portName is what a pre-created port is called in Neutron: the name of the
// instance it was made for, so an operator reading a port list can see which
// one that is, followed by that instance's creation token.
//
// The token is not decoration. Neutron cannot set tags in the create call,
// so the name is the only field carrying anything unique at the instant the
// port comes into existence — which makes it the only way to find a port
// again when the create's response is lost (see the client's CreatePort).
// Server names alone could not do it: they come from a counter that restarts
// with the process, so one name covers several ports across a restart, while
// a token names exactly one port for all time.
//
// The instance name gives way if the two together will not fit. It is the
// half that is only there to be read; the token is the half that has to
// match exactly.
func portName(instanceName, token string) string {
	if room := maxPortNameLength - len(token) - 1; len(instanceName) > room {
		instanceName = instanceName[:room]
	}

	return instanceName + "-" + token
}

// instanceToken returns the creation token a port carries, or "" if it has
// none — a port tagged by a version of the plugin that predates tokens.
func instanceToken(port ports.Port) string {
	for _, tag := range port.Tags {
		if token, ok := strings.CutPrefix(tag, InstanceMetadataKey+":"); ok {
			return token
		}
	}

	return ""
}

// CreatedTagKey is the port-tag key holding the moment the plugin created the
// port, as Unix seconds.
//
// The sweep needs a port's age, and it cannot get it from Neutron: created_at
// only exists on clouds running the standard-attr-timestamp extension, and
// comes back zero everywhere else. Keeping the age in-process instead would
// answer for this process only — a restart between CreatePort and Nova
// listing the server, or a second plugin process mid-rollout, would each see
// a live port with no record and no timestamp and take it for a leak.
//
// A tag is durable, shared, and written in the same PUT as the ownership
// tags, so any port the sweep can see carries its own age. It is also the
// plugin's own clock on both ends of the comparison, which Neutron's
// created_at is not.
const CreatedTagKey = "fleeting-created"

// portCreatedAt returns when the plugin created port. The second return is
// false if the port carries no readable stamp, which the sweep treats as
// "cannot be aged" and therefore never deletes.
func portCreatedAt(port ports.Port) (time.Time, bool) {
	for _, tag := range port.Tags {
		raw, ok := strings.CutPrefix(tag, CreatedTagKey+":")
		if !ok {
			continue
		}

		seconds, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return time.Time{}, false
		}

		return time.Unix(seconds, 0), true
	}

	return time.Time{}, false
}

// maxPortTagLength is Neutron's limit on a single tag. Exceeding it fails the
// tagging call with a 400, which would fail every create, so Init rejects a
// group name that cannot fit instead.
const maxPortTagLength = 60

// tagFilterSeparator is how Neutron delimits the tags in a ?tags= query.
//
// It has no escape. A tag containing one can be written to a port perfectly
// well, but it can never be filtered for: GET /ports?tags=a,b%2Cc asks for
// three tags named "a", "b" and "c", and a port carrying "b,c" matches none
// of them. For this plugin that is worse than an outright failure — creating
// and tagging keeps working, so nothing looks wrong, while the sweep silently
// matches nothing and every failed build leaks its port forever. Init rejects
// the name instead, which is one line of config away from correct.
const tagFilterSeparator = ","

// validatePortTag reports why tag cannot serve as an ownership marker, or nil
// if it can.
func validatePortTag(tag string) error {
	if strings.Contains(tag, tagFilterSeparator) {
		return fmt.Errorf(
			"port tag %q contains %q, which Neutron reads as a separator when filtering tags, so the plugin could never find its own ports again: rename the instance group",
			tag, tagFilterSeparator)
	}

	if len(tag) > maxPortTagLength {
		return fmt.Errorf(
			"port tag %q is %d characters, over Neutron's %d-character limit: shorten the instance group name",
			tag, len(tag), maxPortTagLength)
	}

	return nil
}

// portTags are the tags stamped onto every port this group pre-creates, and
// the plugin's proof of ownership over a port.
//
// Ownership has to be provable, not inferred: the orphan sweep deletes ports
// that no longer have an instance, so it must never act on a port it merely
// believes is its own. Descriptions and names are free-form fields anyone can
// set. Tags are a separate namespace nothing else in a normal project writes,
// Neutron filters on them server-side with AND semantics, and Nova does not
// touch them when it binds the port. A port carrying both of these was
// created by this plugin, for this group, full stop.
//
// The second tag reuses MetadataKey, the same key/value pair that marks the
// group's servers in Nova metadata, so ports and instances carry one
// consistent ownership marker across both services.
func (g *InstanceGroup) portTags() []string {
	return []string{PortDescription, MetadataKey + ":" + g.Name}
}

// preCreatesPorts reports whether this group's networks make the plugin
// create ports of its own. Without a subnet_id, Nova creates the port and
// owns its whole lifecycle, and none of the tagging below applies.
func (g *InstanceGroup) preCreatesPorts() bool {
	return slices.ContainsFunc(g.ServerSpec.Networks, func(n PluginNetwork) bool {
		return n.SubnetID != ""
	})
}

// initPortTagging decides whether the plugin can stamp ownership onto the
// ports it creates, and therefore whether the orphan sweep may run at all.
//
// It runs whether or not this configuration pre-creates ports. A group that
// used to set subnet_id and no longer does still has whatever ports the old
// configuration left in the project, still carrying the tags that prove
// they are this group's — and so still worth reclaiming. Deciding the
// sweep on what future creates will do would make exactly those ports
// invisible, permanently, at the moment nothing will ever attach them
// again.
//
// A tag Neutron cannot store, or cannot be filtered for, fails Init only
// for a group that will create ports — see validatePortTag. Where none will
// be created there is nothing left to get wrong, and refusing to start
// would turn a group name that has always worked into an outage on upgrade;
// the sweep goes off instead, which is the whole of what an unusable tag
// can cost there.
//
// A cloud without the tag extension is never fatal — port pre-creation
// worked there before tagging existed and still does. What that cloud loses
// is the sweep: with no way to prove a port is the plugin's, the only safe
// thing to do with an unattached port is leave it alone, so ports leak and
// the operator is told so plainly.
func (g *InstanceGroup) initPortTagging(ctx context.Context) error {
	for _, tag := range g.portTags() {
		if err := validatePortTag(tag); err != nil {
			if g.preCreatesPorts() {
				return err
			}

			g.log.Warn("Ports this group left behind under an earlier configuration cannot be reclaimed and have to be deleted by hand",
				"err", err)

			return nil
		}
	}

	// Init runs on the context its caller supplies, which need not carry a
	// deadline, and an Init that never returns is a runner that never
	// schedules a job — worse than any answer these probes could give.
	// openStackRequestTimeout backstops each request; this bounds the
	// startup path as a whole, so it either finishes or says why.
	probeCtx, cancel := context.WithTimeout(ctx, initProbeBudget)
	defer cancel()

	supported, err := g.client.SupportsPortTags(probeCtx)
	if err != nil {
		if g.preCreatesPorts() {
			return fmt.Errorf("failed to check whether the cloud supports port tags: %w", err)
		}

		// Same reasoning as the unusable tag above: this group creates no
		// ports, so the only thing the answer decides is whether older
		// ones can be reclaimed. That is not worth refusing to start over
		// on a configuration that started fine before the sweep learned
		// to look at all.
		g.log.Warn("Could not check whether the cloud supports port tags; ports an earlier configuration left behind will not be reclaimed",
			"err", err)

		return nil
	}

	g.portTagging.Store(supported)

	if !supported {
		g.log.Warn("This cloud does not support Neutron port tags (standard-attr-tag), so the plugin cannot prove which pre-created ports are its own; " +
			"orphaned ports will not be reclaimed and have to be deleted by hand")

		return nil
	}

	if g.DisableOrphanPortSweep {
		g.log.Info("Orphaned pre-created ports will not be reclaimed: disable_orphan_port_sweep is set. " +
			"Ports left behind by builds that fail before Nova binds them have to be deleted by hand")
	} else {
		// Said once, at startup, because it is a statement about the
		// project rather than about any port: from here on the plugin
		// deletes, unprompted, and an operator should know that before it
		// does rather than from an audit log afterwards.
		g.log.Info("Orphaned pre-created ports will be reclaimed. The plugin deletes unattached ports in this project that carry its own tags, "+
			"so the project has to be one only this plugin creates such ports in; set disable_orphan_port_sweep if it is shared",
			"tags", strings.Join(g.portTags(), " "), "grace", orphanPortGrace)
	}

	g.reportUntaggedPorts(probeCtx)

	return nil
}

// initProbeBudget bounds the questions Init puts to Neutron before the
// plugin will start. Startup is allowed to fail; it is not allowed to hang.
const initProbeBudget = 30 * time.Second

// reportUntaggedPorts counts the untagged ports lying around the project that
// look like this plugin's, and tells the operator how many there are.
//
// Two things land here. Ports from a version before tagging, carrying the
// bare PortDescription. And ports from a create whose POST /ports response
// never came back — Neutron made the port, the plugin never learned its ID,
// so it could neither tag nor delete it; those carry the group-scoped
// description.
//
// Neither can be reclaimed automatically. A description is not proof of
// ownership — the bare one is shared by every group that ever ran this plugin
// here, and any of them is free-form text an operator could have set — so
// deleting on the strength of it is exactly what the tags exist to avoid. The
// only thing left is to say how many need deleting by hand: once, at startup,
// where someone is looking, rather than every five minutes forever.
func (g *InstanceGroup) reportUntaggedPorts(ctx context.Context) {
	seen := make(map[string]struct{})
	stranded := 0

	for _, description := range []string{PortDescription, g.portDescription()} {
		candidates, err := g.client.ListPortsByDescription(ctx, description)
		if err != nil {
			g.log.Debug("Failed to look for untagged ports", "description", description, "err", err)

			continue
		}

		for _, p := range candidates {
			if _, dup := seen[p.ID]; dup {
				continue
			}

			seen[p.ID] = struct{}{}

			if len(p.Tags) == 0 && p.DeviceID == "" {
				stranded++
			}
		}
	}

	if stranded > 0 {
		g.log.Warn("Found unattached, untagged ports that look like this plugin's. They cannot be reclaimed automatically — "+
			"without tags there is no proof of ownership, and a description is not proof. Check and delete them by hand",
			"count", stranded, "descriptions", PortDescription+", "+g.portDescription())
	}
}

// hasAllTags reports whether port carries every one of tags. The sweep
// re-checks what Neutron already filtered on, because it deletes: a cloud
// that interprets the tags filter as tags-any would otherwise widen the sweep
// to every fleeting port in the project, whichever group made it.
func hasAllTags(port ports.Port, tags []string) bool {
	for _, want := range tags {
		if !slices.Contains(port.Tags, want) {
			return false
		}
	}

	return true
}

// TokenRenewAlways is the token_min_validity value — and the default — that
// renews the Keystone token before every create instead of waiting for it to
// approach expiry.
//
// Nova accepts POST /servers and then keeps the token, reusing it on the
// compute node to create the root volume, so the token has to outlive the
// build rather than just the request. A threshold only guarantees the
// configured minimum: at "10m" a build can start with ten minutes and one
// second of token left, and any build slower than that still dies. Renewing
// unconditionally hands every build a full-lifetime token instead, which is
// the most a client can do and makes the remaining window predictable rather
// than a function of when the last renewal happened to fall.
//
// It is close to free. Creating an instance is already several API calls, so
// one more to Keystone per instance is noise beside the work of booting one,
// and Increase creates serially so they never arrive as a burst.
const TokenRenewAlways = "always"

var _ provider.InstanceGroup = (*InstanceGroup)(nil)

// InstanceGroup is the fleeting provider for OpenStack. Exported fields are
// unmarshalled from the runner's [runners.autoscaler.plugin_config] block, so
// their json tags form the plugin's configuration schema.
type InstanceGroup struct {
	Cloud        string `json:"cloud"`         // cloud to use
	CloudsConfig string `json:"clouds_config"` // optional: path to clouds.yaml
	// AuthFromEnv authenticates from the OS_* environment variables even
	// when a cloud name is set. See logCredentialSource for why the two
	// are worth telling apart out loud.
	AuthFromEnv      bool          `json:"auth_from_env"`
	Name             string        `json:"name"`              // name of the cluster
	NovaMicroversion string        `json:"nova_microversion"` // Microversion for the Nova client
	ServerSpec       ExtCreateOpts `json:"server_spec"`       // instance creation spec
	UseIgnition      bool          `json:"use_ignition"`      // Configure keys via Ignition (Fedora CoreOS / Flatcar)
	BootTimeS        string        `json:"boot_time"`         // optional: how long to wait for the boot-completion marker
	BootTime         time.Duration
	VolumeType       string `json:"volume_type"`
	VolumeSize       int    `json:"volume_size"`
	// TokenMinValidityS is how much life the Keystone token must have left
	// before the plugin asks Nova to build an instance; below that it
	// renews the token first. Empty or TokenRenewAlways renews before every
	// create, "0s" disables the check. See EnsureTokenValidFor for why a
	// create needs this when no other call does.
	TokenMinValidityS string `json:"token_min_validity"`
	TokenMinValidity  time.Duration
	// DisableOrphanPortSweep stops the plugin from reclaiming pre-created
	// ports that no longer belong to an instance. See sweepOrphanPorts for
	// what the sweep assumes about the OpenStack project it runs in, and
	// why that assumption is the reason this switch exists.
	DisableOrphanPortSweep bool `json:"disable_orphan_port_sweep"`
	// DisableLegacyPortCleanup stops the plugin from tearing down an
	// instance's ports on the strength of their description, leaving tags
	// as the only thing it will delete on. See ownsByDescription for what
	// that fallback is for and when it is safe to turn off.
	DisableLegacyPortCleanup bool `json:"disable_legacy_port_cleanup"`

	client   openstackclient.Client
	settings provider.Settings
	log      hclog.Logger

	// imgProps is the image the most recent resolution found: what the
	// next create will boot from, and the fallback for an instance that
	// does not say which image it booted from itself.
	imgProps atomic.Pointer[openstackclient.ImageProperties]

	// imagePropsByRef caches properties per Glance reference, so
	// ConnectInfo can answer for the image each instance actually booted
	// from without a lookup per connection. It is bounded by the number of
	// distinct images the group has booted, which is one until the target
	// of an image_name or image_ref_from_metadata moves.
	imagePropsMu    sync.Mutex
	imagePropsByRef map[string]*openstackclient.ImageProperties

	// lastOrphanSweep is the Unix-nanosecond timestamp of the last
	// sweepOrphanPorts run, so the sweep can run from Update — which fires
	// every update_interval — without listing ports that often. Zero means
	// "never", which makes the first Update after a restart sweep.
	lastOrphanSweep atomic.Int64

	// portTagging records whether this cloud will let the plugin tag ports.
	// It gates both the tags written at CreatePort and the orphan sweep,
	// which has no way to prove ownership without them.
	//
	// Decided at Init, but not fixed there: a cloud can advertise the tag
	// extension and still refuse this account the write, which only the
	// first create finds out (see createPort). Hence atomic — Update reads
	// it while a create may be clearing it.
	portTagging atomic.Bool

	// createReconcileBudget and createReconcileInterval override how long
	// resolveFailedCreate keeps asking Nova whether an unanswered create
	// built something, and how long it waits between asks. Zero means the
	// defaults; only tests set them, so a poll worth thirty seconds in
	// production is worth microseconds in a test run.
	createReconcileBudget   time.Duration
	createReconcileInterval time.Duration

	sshPubKey       string
	instanceCounter atomic.Int32
}

// Init connects to OpenStack, validates the configured server spec, and
// prepares credentials. In Ignition mode it generates the SSH keypair that
// will be injected into each instance.
func (g *InstanceGroup) Init(ctx context.Context, log hclog.Logger, settings provider.Settings) (provider.ProviderInfo, error) {
	g.log = log.With("name", g.Name, "cloud", g.Cloud)
	g.log.Debug("Initializing fleeting-plugin-openstack")

	// Before authenticating: a name the plugin cannot tell apart from
	// another group's is not worth a round trip to Keystone to discover.
	if err := validateGroupName(g.Name); err != nil {
		return provider.ProviderInfo{}, err
	}

	// Kept rather than passed inline: New fills in whatever the OS_*
	// environment supplies, so this is the only place the resolved
	// credential source can be read back.
	authConfig := &openstackclient.EnvCloudConfig{
		CloudConfig: openstackclient.CloudConfig{
			ClientConfigFile:  g.CloudsConfig,
			Cloud:             g.Cloud,
			ComputeAPIVersion: g.NovaMicroversion,
		},
		FromEnv: g.AuthFromEnv,
	}

	var err error

	g.client, err = openstackclient.New(ctx, authConfig, nil)
	if err != nil {
		return provider.ProviderInfo{}, err
	}

	g.logCredentialSource(authConfig)

	_, err = g.ServerSpec.ToServerCreateMap()
	if err != nil {
		return provider.ProviderInfo{}, fmt.Errorf("failed to check server_spec: %w", err)
	}

	if err := validateNameTemplate(g.ServerSpec.Name); err != nil {
		return provider.ProviderInfo{}, err
	}

	if err := g.validateReservedMetadata(); err != nil {
		return provider.ProviderInfo{}, err
	}

	if err := g.initImageProperties(ctx); err != nil {
		return provider.ProviderInfo{}, err
	}

	if err := g.validateBootVolume(); err != nil {
		return provider.ProviderInfo{}, err
	}

	if !g.UseIgnition && !settings.UseStaticCredentials {
		return provider.ProviderInfo{}, fmt.Errorf("only static credentials supported in Cloud-Init mode")
	}

	if g.UseIgnition {
		err = g.initSSHKey(ctx, log, &settings)
		if err != nil {
			return provider.ProviderInfo{}, err
		}
	}

	g.BootTime, err = parseBootTime(g.BootTimeS)
	if err != nil {
		return provider.ProviderInfo{}, err
	}

	g.TokenMinValidity, err = resolveTokenMinValidity(g.TokenMinValidityS)
	if err != nil {
		return provider.ProviderInfo{}, err
	}

	g.warnIfTokenRenewalIneffective()

	if err := g.initPortTagging(ctx); err != nil {
		return provider.ProviderInfo{}, err
	}

	g.settings = settings
	if _, err := g.getInstances(ctx); err != nil {
		return provider.ProviderInfo{}, err
	}

	return provider.ProviderInfo{
		ID:        path.Join("openstack", g.Cloud, g.Name),
		MaxSize:   1000,
		Version:   Version,
		BuildInfo: BuildInfo(),
	}, nil
}

// Update reports the current state of every instance in the group. An ACTIVE
// server is only promoted to StateRunning once boot_time has elapsed or its
// console output shows cloud-init/Ignition has finished, so the runner does
// not dispatch jobs to a machine that is not ready.
//
// Only a failure to enumerate the group at all is returned as an error.
// Per-instance failures (a delete Nova rejects, console output that isn't
// available yet) are logged and the instance is reported with its best-known
// state instead, because the provisioner treats a non-nil Update as "this
// snapshot is untrustworthy" and skips provision() and suspend() for the
// whole cycle (see fleeting's provisioner loop). Failing the cycle over one
// sick instance would stop the group from ever scaling up again: the plugin
// reports such instances as StateDeleting, and removal() deliberately skips
// StateDeleting instances, so nothing else would retry them either.
func (g *InstanceGroup) Update(ctx context.Context, update func(instance string, state provider.State)) error {
	instances, err := g.getInstances(ctx)
	if err != nil {
		return err
	}

	for _, srv := range instances {
		state := provider.StateCreating
		lg := g.log.With("server_id", srv.ID, "created", srv.Created, "status", srv.Status)

		switch srv.Status {
		case "BUILD", "MIGRATING", "REBUILD",
			"REBOOT", "HARD_REBOOT", "RESIZE", "REVERT_RESIZE", "PASSWORD":
			// Transient: Nova is doing something to the instance and it
			// is expected to land back in ACTIVE (or ERROR) on its own.
			// Report StateCreating so the runner stops scheduling onto it
			// without the plugin destroying a machine that is coming back.

		case "DELETED", "SHUTOFF", "UNKNOWN", "ERROR",
			"SOFT_DELETED", "SUSPENDED", "SHELVED", "SHELVED_OFFLOADED",
			"PAUSED", "RESCUE", "VERIFY_RESIZE":
			// Nova has either given up on this instance (ERROR) or it will
			// never come back to a usable state on its own (SHUTOFF,
			// UNKNOWN, and DELETED — the last can still show up briefly
			// here since ListServers doesn't guarantee it's gone yet;
			// SOFT_DELETED is awaiting reclaim; SUSPENDED, SHELVED,
			// SHELVED_OFFLOADED, PAUSED, RESCUE and VERIFY_RESIZE each
			// need an explicit resume, unshelve, unpause, unrescue or
			// confirm-resize that the plugin never issues, since Init does
			// not advertise CapabilitySuspendResume).
			//
			// That last group is the whole reason this list is not just
			// about broken instances. Reported as transient they would be
			// StateCreating forever: fleeting's prune only drops an
			// instance that stops being reported, so one the plugin keeps
			// describing holds its slot against max_instances until
			// someone notices, and nothing in the runner will ever issue
			// the action that would free it.
			//
			// The runner never asks us to remove an instance on its own
			// initiative: Decrease is only called for instances an operator
			// explicitly requested removal of via the executor. Reporting
			// StateTimeout here (as this used to) doesn't fix that either —
			// the provisioner just stops tracking the instance without ever
			// calling Decrease. Either way, without deleting it ourselves,
			// a broken instance sits in the tenant, consuming quota and
			// cost, forever. So the plugin cleans it up directly, the same
			// way Decrease would.
			if srv.Status == "ERROR" {
				lg.Warn("Instance is in ERROR state; deleting it")
			}

			if delErr := g.deleteInstance(ctx, srv.ID); delErr != nil {
				// Logged, not returned: see the note on Update. The
				// instance is still reported as StateDeleting so the
				// provisioner keeps tracking it, and the next cycle
				// retries the delete.
				lg.Error("Failed to delete broken instance; will retry next cycle", "err", delErr)
			}

			state = provider.StateDeleting

		case "ACTIVE":
			if srv.Created.Add(g.BootTime).Before(time.Now()) {
				// treat all nodes running long enough as Running
				state = provider.StateRunning
			} else {
				// Console output is not always available the moment a
				// server reports ACTIVE, and some clouds answer with a
				// transient 409/404 while it is being collected. Treat
				// that as "not ready yet" and re-check next cycle rather
				// than failing the update: dropping out of the loop here
				// would leave the instance unreported, and after five
				// missed updates the provisioner prunes it as timed out
				// while the real server keeps running.
				log, err := g.client.ShowServerConsoleOutput(ctx, srv.ID)
				if err != nil {
					lg.Warn("Failed to read console output; treating instance as still booting", "err", err)
					update(srv.ID, state)

					continue
				}

				switch {
				case !g.UseIgnition && IsCloudInitFinished(log):
					lg.Info("Instance cloud-init finished")
					state = provider.StateRunning

				case g.UseIgnition && IsIgnitionFinished(log):
					lg.Info("Instance ignition finished")
					state = provider.StateRunning

				default:
					lg.Debug("Instance boot time not passed and cloud-init/ignition not finished", "boot_time", g.BootTime)
				}
			}

		default:
			// A status no Nova release this plugin has seen produces.
			// Treat it as transient rather than deleting a machine we
			// don't understand, but say so: an instance parked here is
			// reported StateCreating on every cycle, and nothing prunes a
			// StateCreating instance that keeps showing up in the list, so
			// it would otherwise occupy a slot in the group silently.
			lg.Warn("Instance has an unrecognized status; treating it as still creating")
		}

		update(srv.ID, state)
	}

	g.sweepOrphanPorts(ctx, liveInstanceTokens(instances), liveServerIDs(instances))

	return nil
}

// liveInstanceTokens collects the creation tokens of the group's servers,
// whatever state they are in. A port tagged with a token in this set was made
// for an instance Nova still knows about, which may yet bind it.
func liveInstanceTokens(instances []servers.Server) map[string]struct{} {
	tokens := make(map[string]struct{}, len(instances))
	for _, srv := range instances {
		if token := srv.Metadata[InstanceMetadataKey]; token != "" {
			tokens[token] = struct{}{}
		}
	}

	return tokens
}

// liveServerIDs collects the IDs of the group's servers, so the sweep can
// tell a port Neutron records as bound to an instance that exists from one
// bound to a server Nova no longer has.
func liveServerIDs(instances []servers.Server) map[string]struct{} {
	ids := make(map[string]struct{}, len(instances))
	for _, srv := range instances {
		ids[srv.ID] = struct{}{}
	}

	return ids
}

// orphanPortGrace is how long a port is protected purely for being new,
// counted from the creation stamp in its tags (see CreatedTagKey).
//
// Age alone is not an ownership signal and must never be treated as one: a
// build can sit unscheduled — waiting on capacity, on a volume, on
// Neutron — for far longer than any threshold worth picking, and its port
// stays unattached the whole time because device_id is written on the compute
// node. That is what the creation token is for. The grace period covers only
// the window they cannot see: between CreatePort and Nova listing the server,
// no server carries the token yet.
const orphanPortGrace = 30 * time.Minute

// orphanPortSweepInterval is the minimum time between sweeps. Update runs
// every update_interval (seconds), and orphans accrue over hours, so there is
// nothing to gain from listing ports on every cycle.
const orphanPortSweepInterval = 5 * time.Minute

// orphanPortSweepBudget caps how long one sweep may spend deleting. The sweep
// runs inside Update, which the provisioner calls from the goroutine that
// also drives reconcile and provision, so an unbounded batch would stall
// scaling — and unlike an instance teardown, nothing is waiting on the
// result.
const orphanPortSweepBudget = 5 * time.Second

// orphanPortLookupBudget caps how long one sweep may spend working out what
// to delete — the port listing, and any question it has to put to Nova
// about a port's recorded binding.
//
// The deleting has had a budget for a while; the reads that decide what to
// delete did not, and the listing is the call most likely to hang. Update
// runs on the context fleeting builds with context.Background, so it carries
// no deadline at all, and the plugin's OpenStack HTTP client sets none
// either — a Neutron that accepts the connection and then goes quiet would
// hold the single goroutine that drives reconcile, provision and Decrease
// for as long as the socket stayed open. Nothing waits on a sweep, so it
// gets a deadline of its own and a cycle it cannot finish is simply skipped;
// the next one is five minutes away.
//
// Separate from orphanPortSweepBudget rather than one deadline over both, so
// a slow read cannot quietly spend the time the deletes were promised.
const orphanPortLookupBudget = 5 * time.Second

// sweepOrphanPorts deletes pre-created ports that no instance owns.
//
// deleteInstance can only clean up ports Nova has already attached: it finds
// them with ListPortsByDeviceID, and device_id is set by Nova during network
// allocation on the compute node. Every path that loses a port before that
// point, or that removes a server without going through deleteInstance,
// leaks it permanently — an instance whose build dies before it is scheduled,
// an operator deleting a wedged server by hand, a provisioner that prunes an
// instance instead of calling Decrease, or a DeleteServer that fails with
// anything other than 404. Each leak holds an address in the subnet's
// allocation pool, and a subnet that runs out stops the group from scaling at
// all.
//
// So this reconciles against the plugin's own markers instead of the Nova
// binding, and it answers two separate questions in order.
//
// Is the port ours? Decided by portTags, and only by portTags. Nothing else
// in a project writes them, Neutron ANDs them server-side, and Nova leaves
// them alone when it binds the port — so a port that comes back from this
// listing was demonstrably created by this plugin for this group. Ports the
// plugin cannot prove it owns are never touched, whatever they look like.
//
// What tags prove, precisely, is that nothing else in the project uses these
// two strings. They are not a credential: Neutron scopes port RBAC by
// project, so any principal that can tag a port here can equally delete it
// here, and dressing a port up in this plugin's markers to have the sweep
// remove it buys an attacker nothing they could not do in one call already. A
// signature would change none of that. What the tags cannot survive is a
// second workload that writes the same markers by coincidence or by
// copy-paste, so the prerequisite is the ordinary one for an autoscaler: an
// OpenStack project this plugin is the only such user of. A project shared
// with something else should set disable_orphan_port_sweep and reclaim ports
// by hand. Init states which way it is running, once, at startup.
//
// Is it still in use? Three checks, and a port has to fail all of them.
//
// The binding Neutron records. A device_id naming one of the group's own
// servers is deleteInstance's business and never the sweep's. A device_id
// naming nothing the group has is not the same thing as no binding at all,
// so it is put to Nova directly rather than assumed either way — see
// confirmDetachedPorts.
//
// The creation token, generated before CreatePort and written onto both the
// port and the server, so it survives every failure mode above and — unlike a
// name from a counter that restarts with the process — is never handed out
// twice. liveTokens is the snapshot Update just built, servers in every
// state, since anything Nova still knows about might yet bind its port.
//
// The creation stamp, for the window before Nova lists the server at all: a
// port younger than orphanPortGrace is too new to judge. Both signals live on
// the port itself rather than in this process, so a restart mid-create, or a
// second plugin process during a rollout, reads exactly what the process that
// made the port would have — see CreatedTagKey.
//
// Failures are logged and the sweep is abandoned for this cycle — it is
// opportunistic cleanup, never a reason to fail an Update.
func (g *InstanceGroup) sweepOrphanPorts(ctx context.Context, liveTokens, liveServers map[string]struct{}) {
	if g.DisableOrphanPortSweep {
		return
	}

	if !g.portTagging.Load() {
		// No tags means no proof of ownership, and the sweep deletes. Init
		// has already said so once; saying it again every five minutes
		// would not make the cloud grow the extension.
		return
	}

	now := time.Now()

	last := g.lastOrphanSweep.Load()
	if now.Sub(time.Unix(0, last)) < orphanPortSweepInterval {
		return
	}

	// Claim the slot before doing the work, so a concurrent Update skips the
	// sweep rather than duplicating it.
	if !g.lastOrphanSweep.CompareAndSwap(last, now.UnixNano()) {
		return
	}

	tags := g.portTags()

	lookupCtx, cancelLookup := context.WithTimeout(ctx, orphanPortLookupBudget)
	defer cancelLookup()

	allPorts, err := g.client.ListPortsByTags(lookupCtx, tags)
	if err != nil {
		g.log.Warn("Failed to list pre-created ports; skipping orphan sweep", "err", err)

		return
	}

	var (
		orphans        []string
		suspects       []ports.Port
		unattributable int
		undatable      int
	)

	for _, p := range allPorts {
		token := instanceToken(p)
		_, live := liveTokens[token]
		_, boundToLiveServer := liveServers[p.DeviceID]
		createdAt, dated := portCreatedAt(p)

		switch {
		case !hasAllTags(p, tags):
			// Neutron filters server-side; re-check so a cloud that ORs the
			// tags filter instead of ANDing it cannot widen the sweep to
			// another group's ports.

		case boundToLiveServer:
			// Attached to an instance the group still has. deleteInstance
			// owns this one.

		case token == "":
			// Tagged as ours, but by a version that predates creation
			// tokens, so there is nothing that says which instance it was
			// made for — and without that, no way to tell a leak from a
			// live build.
			unattributable++

		case live:
			// The instance this port was made for is still in the group's
			// server list. However long it has been unattached, Nova can
			// still bind it — a build waiting on capacity or on a volume
			// looks exactly like this, and taking its port away turns a
			// slow build into a failed one.

		case !dated:
			// Tagged and attributable, but with no readable creation stamp,
			// so its age is unknown — and an unattached port of unknown age
			// could belong to a create still in flight. Never delete on a
			// guess.
			undatable++

		case now.Sub(createdAt) <= orphanPortGrace:
			// Too young to judge: the instance may simply not be in Nova's
			// server list yet. A clock that has gone backwards lands here
			// too, which is the safe side to fail on.

		case p.DeviceID != "":
			// Old enough, made for an instance the group no longer has, and
			// yet Neutron still records a binding. Either the listing above
			// missed the server or the binding outlived it, and only Nova
			// can say which.
			suspects = append(suspects, p)

		default:
			orphans = append(orphans, p.ID)
		}
	}

	orphans = append(orphans, g.confirmDetachedPorts(lookupCtx, suspects)...)

	if undatable > 0 {
		g.log.Warn("Ports tagged as this group's carry no readable creation time and cannot be aged; delete them by hand if they are leaks",
			"count", undatable)
	}

	if unattributable > 0 {
		// Once per sweep, not once per port, and the count is the point:
		// these will never be reclaimed, so an operator needs to know how
		// many to look at rather than watch a number that never drops.
		g.log.Warn("Ports tagged as this group's carry no creation token and cannot be attributed to an instance; delete them by hand if they are leaks",
			"count", unattributable)
	}

	if len(orphans) == 0 {
		return
	}

	g.log.Info("Deleting orphaned pre-created ports", "count", len(orphans), "grace", orphanPortGrace)

	// Update runs on the same goroutine the provisioner uses for reconcile
	// and provision, so the sweep gets a budget well under update_interval
	// rather than cleanupPorts' full per-instance timeout. Orphans are
	// permanent; whatever this run does not get to, the next one will.
	sweepCtx, cancel := context.WithTimeout(ctx, orphanPortSweepBudget)
	defer cancel()

	g.deleteOrphanPorts(sweepCtx, orphans)
}

// confirmDetachedPorts picks out the suspects whose device_id names a server
// Nova no longer has, and returns their IDs for deletion.
//
// A port with a device_id is normally deleteInstance's and the sweep leaves
// it alone. But device_id is Neutron's record of a binding, not Nova's, and
// it outlives a teardown Neutron never finished: cleanupPorts stops waiting
// after portCleanupTimeout and Decrease reports success either way, so a
// release that stalled leaves a port pointing at a server that is gone.
// Skipping on device_id alone would hide that port from every later sweep —
// a permanent leak of exactly the kind the sweep exists to catch.
//
// The group's own server list cannot settle it. getInstances filters by the
// group metadata key, so a server whose metadata was edited, or one missing
// from a momentarily inconsistent listing, would read as gone while its VM
// is running. Only a 404 from Nova counts here. The server still being
// there, or the question failing to get an answer, both leave the port for
// the next sweep, which costs five minutes and no correctness.
//
// Even then the delete is a single attempt on a port Neutron may still
// consider bound. A 409 is the cloud saying the binding is real after all,
// and deleteOrphanPorts treats it as such.
func (g *InstanceGroup) confirmDetachedPorts(ctx context.Context, suspects []ports.Port) []string {
	var detached []string

	for _, p := range suspects {
		if ctx.Err() != nil {
			g.log.Debug("Ran out of time checking ports against Nova; leaving the rest for the next sweep",
				"remaining", len(suspects)-len(detached))

			break
		}

		_, err := g.client.GetServer(ctx, p.DeviceID)

		switch {
		case gophercloud.ResponseCodeIs(err, http.StatusNotFound):
			g.log.Info("Port is still recorded against a server Nova no longer has; reclaiming it",
				"port_id", p.ID, "server_id", p.DeviceID)

			detached = append(detached, p.ID)

		case err != nil:
			g.log.Debug("Could not ask Nova about the server a port is recorded against; leaving the port alone",
				"port_id", p.ID, "server_id", p.DeviceID, "err", err)
		}
	}

	return detached
}

// Increase requests delta additional instances and reports how many creation
// requests OpenStack accepted. Failures are logged and joined into err, but do
// not abort the remaining requests.
func (g *InstanceGroup) Increase(ctx context.Context, delta int) (succeeded int, err error) {
	for idx := 0; idx < delta; idx++ {
		id, err2 := g.createInstance(ctx)
		if err2 != nil {
			g.log.Error("Failed to create instance", "err", err2)
			err = errors.Join(err, err2)
		} else {
			g.log.Info("Instance creation request successful", "id", id)
			succeeded++
		}
	}

	g.log.Info("Increase", "delta", delta, "succeeded", succeeded)

	return
}

// maxConcurrentDeletes bounds how many instances Decrease tears down at
// once. Deleting an instance can block for as long as portCleanupTimeout
// while Nova detaches its pre-created ports, and the runner's provisioner
// calls Decrease synchronously from the single goroutine that also drives
// reconcile and provision — so a serial loop over a large batch would stall
// all scaling for minutes. The cap keeps that bounded without turning a
// scale-to-zero into a burst of hundreds of simultaneous API calls.
const maxConcurrentDeletes = 10

// Decrease deletes the named instances and returns those whose deletion was
// accepted. Ports the plugin pre-created for a subnet_id are looked up before
// the server is deleted and removed afterwards.
//
// Instances are deleted concurrently (see maxConcurrentDeletes), but
// succeeded is returned in the caller's order so the result is deterministic.
func (g *InstanceGroup) Decrease(ctx context.Context, instances []string) (succeeded []string, err error) {
	if len(instances) == 0 {
		return nil, nil
	}

	errs := make([]error, len(instances))

	var wg sync.WaitGroup
	sem := make(chan struct{}, maxConcurrentDeletes)

	for i, id := range instances {
		wg.Add(1)

		go func() {
			defer wg.Done()

			sem <- struct{}{}
			defer func() { <-sem }()

			errs[i] = g.deleteInstance(ctx, id)
		}()
	}

	wg.Wait()

	succeeded = make([]string, 0, len(instances))
	for i, id := range instances {
		if errs[i] != nil {
			g.log.Error("Failed to delete instance", "err", errs[i], "id", id)
			err = errors.Join(err, errs[i])

			continue
		}

		g.log.Info("Instance deletion request successful", "id", id)
		succeeded = append(succeeded, id)
	}

	g.log.Info("Decrease", "instances", instances, "succeeded", len(succeeded))

	return succeeded, err
}

// deleteInstance deletes id and cleans up the ports pre-created for it: those
// carrying this group's tags, or its description (see ownsByDescription). Port lookup happens before server deletion since
// ListPortsByDeviceID needs the still-existing device. A 404 from
// DeleteServer means id is already gone, which is treated as success so
// callers don't have to special-case it.
//
// Shared by Decrease (runner-requested removal) and Update (the plugin's
// own cleanup of instances that will not return to service by themselves).
func (g *InstanceGroup) deleteInstance(ctx context.Context, id string) error {
	// Collect the ports the plugin pre-created before deleting the server,
	// so we can clean them up afterwards.
	var portIDs []string
	serverPorts, listErr := g.client.ListPortsByDeviceID(ctx, id)
	if listErr != nil {
		g.log.Warn("Failed to list ports for server", "id", id, "err", listErr)
	} else {
		tags := g.portTags()

		for _, p := range serverPorts {
			if hasAllTags(p, tags) || g.ownsByDescription(p) {
				portIDs = append(portIDs, p.ID)
			}
		}
	}

	if err := g.client.DeleteServer(ctx, id); err != nil && !gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
		return err
	}

	g.cleanupPorts(ctx, portIDs)

	return nil
}

// ownsByDescription reports whether p is one of this group's on the
// strength of its description alone.
//
// A description is not proof of anything: it is free-form text an operator
// can set on any port, which is exactly why the orphan sweep refuses to
// act on one. It is accepted here, and only here, because these ports are
// already attached to the server being deleted — a port the plugin created
// before it tagged, or before the description carried the group name, has
// to be torn down with its instance across an upgrade, and nothing else
// ever will: Nova does not delete a port it did not create, and the sweep
// cannot prove ownership of an untagged one.
//
// The whole string, never the prefix. A secondary port someone called
// "fleeting-plugin-openstack-backup" is not the plugin's to delete.
//
// What that still cannot rule out is a port an operator called exactly
// PortDescription and attached to a worker by hand — every group that ever
// ran this plugin in the project writes that same bare marker. So the
// fallback can be switched off: once no instance predates port tagging,
// disable_legacy_port_cleanup leaves tags as the only thing that deletes
// anything. Init reports how many untagged ports are left in the project,
// which is the signal for when that is true.
func (g *InstanceGroup) ownsByDescription(p ports.Port) bool {
	if g.DisableLegacyPortCleanup {
		return false
	}

	return p.Description == g.portDescription() || p.Description == PortDescription
}

func (g *InstanceGroup) getInstances(ctx context.Context) ([]servers.Server, error) {
	allServers, err := g.client.ListServers(ctx)
	if err != nil {
		return nil, err
	}

	filteredServers := make([]servers.Server, 0, len(allServers))
	for _, srv := range allServers {
		cluster, ok := srv.Metadata[MetadataKey]
		if !ok || cluster != g.Name {
			continue
		}

		filteredServers = append(filteredServers, srv)
	}

	return filteredServers, nil
}

// logCredentialSource says, once, which credentials the plugin came up on.
//
// Nothing else does. The two sources produce entirely different
// identities, and which one wins is not visible in the configuration: a
// cloud name takes precedence over the OS_* variables, and OS_CLOUD in the
// runner's environment supplies a cloud name whether or not the plugin
// config mentions one. An operator staring at a permission error, or at
// resources appearing in the wrong project, should not have to read this
// source to find out which account they are.
func (g *InstanceGroup) logCredentialSource(authConfig *openstackclient.EnvCloudConfig) {
	switch {
	case authConfig.FromEnv && authConfig.Cloud != "":
		g.log.Info("Authenticated from the OS_* environment variables; the cloud name is ignored because auth_from_env is set",
			"cloud", authConfig.Cloud)

	case authConfig.Cloud != "":
		g.log.Info("Authenticated from clouds.yaml", "cloud", authConfig.Cloud, "clouds_config", g.CloudsConfig)

	default:
		g.log.Info("Authenticated from the OS_* environment variables")
	}
}

// validateGroupName rejects a name that cannot serve as an ownership
// boundary.
//
// The name is the whole of that boundary. It scopes the Nova metadata
// getInstances filters the group on, the tag the orphan sweep deletes by,
// and the provider ID the runner tracks the group under — so two
// configurations that share it discover each other's instances and delete
// each other's ports, each of them behaving exactly as designed. Empty is
// how that happens by accident: a configuration that simply omits name
// gets it, and so does every other one.
//
// Surrounding whitespace is refused for the reason one step along: " ci"
// and "ci" are different namespaces that no log line, dashboard or tag
// listing will ever render as different.
func validateGroupName(name string) error {
	if name == "" {
		return errors.New(
			"name is required: it is what tells this group's instances and ports from another group's, and every group that omits it shares one namespace")
	}

	if strings.TrimSpace(name) != name {
		return fmt.Errorf(
			"name %q begins or ends with whitespace, which nothing that displays it will show: remove it", name)
	}

	return nil
}

// validateReservedMetadata rejects a server_spec.metadata that collides with
// the Nova metadata keys the plugin writes onto every instance it creates.
//
// createInstance overwrites all three, so a configuration that also
// sets one loses its value with nothing said — the case worth catching,
// since metadata is read by cloud-init, by policy, and by inventory, and a
// value that silently never arrives is a long afternoon.
//
// InstanceMetadataKey and ImageMetadataKey are refused outright. The orphan
// sweep reads the first back to decide whether a port's instance still exists,
// and ConnectInfo reads the second to find the image an instance booted from,
// so the plugin cannot yield either, and both are new enough that no working
// deployment can be relying on the overwrite.
//
// MetadataKey is only warned about. The plugin has always written it and
// getInstances filters the group on it, so anyone who sets it is running
// today with the plugin's value in place and their own ignored; refusing to
// start would turn a setting that has never worked into an outage on
// upgrade.
func (g *InstanceGroup) validateReservedMetadata() error {
	if _, taken := g.ServerSpec.Metadata[InstanceMetadataKey]; taken {
		return fmt.Errorf(
			"server_spec.metadata sets %q, which the plugin writes on every instance to tie it to the ports pre-created for it: put your value under a key of its own",
			InstanceMetadataKey)
	}

	if _, taken := g.ServerSpec.Metadata[ImageMetadataKey]; taken {
		return fmt.Errorf(
			"server_spec.metadata sets %q, which the plugin writes on every instance to record the image it booted from: put your value under a key of its own",
			ImageMetadataKey)
	}

	if _, taken := g.ServerSpec.Metadata[MetadataKey]; taken {
		g.log.Warn("server_spec.metadata sets a key the plugin owns and overwrites on every instance, so the configured value never reaches Nova",
			"key", MetadataKey, "written_instead", g.Name)
	}

	return nil
}

// parseBootTime turns the configured boot_time into the window Update
// gives an instance to finish provisioning itself.
//
// time.ParseDuration takes "-10m" happily, and a negative boot_time is not
// a shorter wait but no wait at all: Update asks whether created+boot_time
// is in the past, and for a negative one it always is. Every ACTIVE
// instance is then reported Running without cloud-init or Ignition having
// been asked whether it finished, and the first job lands on a machine
// still installing itself — the one failure this setting exists to
// prevent, produced by the setting.
func parseBootTime(bootTime string) (time.Duration, error) {
	if bootTime == "" {
		return 0, nil
	}

	parsed, err := time.ParseDuration(bootTime)
	if err != nil {
		return 0, fmt.Errorf("failed to parse boot_time: %w", err)
	}

	if parsed < 0 {
		return 0, fmt.Errorf(
			"boot_time is how long an instance may take to become usable, so it cannot be negative: got %q",
			bootTime)
	}

	return parsed, nil
}

// validateBootVolume rejects a boot-volume configuration createInstance
// would silently ignore.
//
// volume_size and volume_type describe one thing between them — a fresh
// volume of that size and that type, to boot from instead of ephemeral
// disk — and createInstance appends the block device only when it has
// both. Supplying one alone used to pass Init and then do nothing: the
// instance booted from ephemeral storage, which is the opposite of what
// was asked for and is invisible until something goes looking at where the
// root disk actually lives.
//
// A negative size is refused for the same reason it would be caught later
// anyway, only here the operator is told which setting is wrong instead of
// reading it out of a Nova rejection on the first scale-up.
func (g *InstanceGroup) validateBootVolume() error {
	switch {
	case g.VolumeSize < 0:
		return fmt.Errorf("volume_size is a size in gigabytes and cannot be negative: got %d", g.VolumeSize)

	case g.VolumeSize == 0 && g.VolumeType == "":
		return nil

	case g.VolumeSize == 0:
		return fmt.Errorf(
			"volume_type is set to %q but volume_size is not, so no boot volume would be created and the instance would boot from ephemeral disk: set both, or neither",
			g.VolumeType)

	case g.VolumeType == "":
		return fmt.Errorf(
			"volume_size is set to %d but volume_type is not, so no boot volume would be created and the instance would boot from ephemeral disk: set both, or neither",
			g.VolumeSize)
	}

	if slices.ContainsFunc(g.ServerSpec.BlockDevice, func(blockDevice servers.BlockDevice) bool {
		return blockDevice.BootIndex == 0
	}) {
		return fmt.Errorf("volume_size and volume_type can only be specified if there is no server_spec.block_device_mapping_v2 with boot_index set to 0")
	}

	return nil
}

// validateNameTemplate rejects a server_spec.name that createInstance cannot
// expand into a distinct per-instance name.
//
// createInstance runs the name through fmt.Sprintf with the group's instance
// counter, so it has to carry exactly one integer verb. Misuse is not a hard
// failure — fmt reports it inline instead, so a template like "runner" turns
// into the literal server name "runner%!(EXTRA int=1)" and every instance in
// the group carries that marker for its whole life. Catch it at Init, where
// the operator still sees the error, rather than at the Nova API.
//
// Note the counter is per-process and restarts at zero when the plugin does,
// so names repeat across restarts. Nova permits that; instance identity comes
// from the server ID and the MetadataKey label, never the name.
func validateNameTemplate(name string) error {
	// Any misuse of the template — no verb, a non-integer verb, or more than
	// one — shows up as a %!-prefixed error marker in the expansion.
	if expanded := fmt.Sprintf(name, 1); strings.Contains(expanded, "%!") {
		return fmt.Errorf(
			"server_spec.name %q must contain exactly one integer format verb (for example %q) so instances in a group get distinct names, but expanding it produced %q",
			name, "runner-%d", expanded)
	}

	return nil
}

// resolveTokenMinValidity turns the configured token_min_validity into the
// window createInstance enforces. Unset or "always" renews before every
// create; a duration renews only below that threshold; an explicit zero opts
// out and leaves token renewal entirely reactive.
func resolveTokenMinValidity(configured string) (time.Duration, error) {
	if configured == "" || configured == TokenRenewAlways {
		return openstackclient.AlwaysRenewToken, nil
	}

	minValidity, err := time.ParseDuration(configured)
	if err != nil {
		return 0, fmt.Errorf("failed to parse token_min_validity: %w", err)
	}

	if minValidity < 0 {
		return 0, fmt.Errorf("token_min_validity must not be negative, got %q", configured)
	}

	return minValidity, nil
}

// warnIfTokenRenewalIneffective reports, once at startup, the two ways
// token_min_validity can be configured and still do nothing. Neither is worth
// refusing to start over — the plugin works, it just cannot offer the
// protection the setting implies — but silently accepting a setting that
// cannot take effect would leave the operator believing they are covered.
func (g *InstanceGroup) warnIfTokenRenewalIneffective() {
	if g.TokenMinValidity <= 0 {
		return
	}

	if !g.client.CanRenewToken() {
		g.log.Warn("token_min_validity is set but this credential cannot re-authenticate into a "+
			"longer-lived token (TOTP passcode auth, or a pre-issued token from clouds.yaml's "+
			"auth.token or OS_TOKEN), so every create runs on whatever life the current token "+
			"has left",
			"token_min_validity", g.TokenMinValidityS)

		return
	}

	if g.TokenMinValidity == openstackclient.AlwaysRenewToken {
		return
	}

	// The token was issued moments ago, so its remaining life is as close to
	// the cloud's full token lifetime as we will ever measure. A threshold
	// above that can never be met, however often the plugin renews.
	if lifetime, ok := g.client.TokenValidFor(); ok && lifetime < g.TokenMinValidity {
		g.log.Warn("token_min_validity exceeds this cloud's Keystone token lifetime, so every "+
			"create will renew and still fall short of the configured window",
			"token_min_validity", g.TokenMinValidity, "token_lifetime", lifetime.Round(time.Second))
	}
}

// resolveImage looks up the image the group's server_spec names indirectly
// and caches the properties that come back with it, returning the Glance
// reference to boot from — or "" when server_spec already carries an
// explicit image_ref and there is nothing to look up.
//
// image_name wins over image_ref_from_metadata, and both win over an
// explicit image_ref. That order is not new; it is what createInstance has
// always done, and having one function apply it is what lets Init cache the
// same image a create would pick.
func (g *InstanceGroup) resolveImage(ctx context.Context) (string, error) {
	switch {
	case g.ServerSpec.ImageName != "":
		imageRef, imgProps, err := g.client.GetImageByName(ctx, g.ServerSpec.ImageName)
		if err != nil {
			return "", err
		}

		g.imgProps.Store(imgProps)
		g.log.Debug("Image resolved by name", "image_name", g.ServerSpec.ImageName, "image_ref", imageRef)

		return imageRef, nil

	case g.ServerSpec.ImageRefFromMetadata != "":
		imageRef, imgProps, err := g.client.GetImageByMetadata(ctx, g.ServerSpec.ImageRefFromMetadata)
		if err != nil {
			return "", err
		}

		g.imgProps.Store(imgProps)
		g.log.Debug("Image resolved by metadata",
			"metadata_key", g.ServerSpec.ImageRefFromMetadata, "image_ref", imageRef)

		return imageRef, nil
	}

	return "", nil
}

// initImageProperties caches the image-derived connection details at startup.
//
// ConnectInfo needs them for every instance it is asked about, including the
// ones already running when the process started. Only an explicit image_ref
// used to be resolved here; image_name and image_ref_from_metadata were left
// to the first create. A runner restarted with instances in flight therefore
// had no os_admin_user to offer, and since supplying it through the image is
// the reason to leave connector_config.username unset, resolveUsername
// failed every reconnect until some later create happened to fill the cache.
//
// An unreadable image_ref is still fatal: naming an image that does not
// exist is a configuration error, and that check has always been here. The
// two indirect forms only warn. Every create resolves them again, so a group
// that starts today keeps starting — failing Init over one Glance hiccup
// would ground a working fleet for a lookup it does not yet need.
func (g *InstanceGroup) initImageProperties(ctx context.Context) error {
	if g.ServerSpec.ImageName != "" || g.ServerSpec.ImageRefFromMetadata != "" {
		if _, err := g.resolveImage(ctx); err != nil {
			g.log.Warn("Could not resolve the configured image at startup; instances already "+
				"running cannot be connected to until a create resolves it. Setting "+
				"connector_config.username removes the dependency",
				"err", err)
		}

		return nil
	}

	if g.ServerSpec.ImageRef == "" {
		return nil
	}

	imgProps, err := g.client.GetImageProperties(ctx, g.ServerSpec.ImageRef)
	if err != nil {
		return err
	}

	g.imgProps.Store(imgProps)

	return nil
}

func (g *InstanceGroup) createInstance(ctx context.Context) (string, error) {
	// Before anything is allocated, so a failure here leaves no ports to
	// clean up. Nova holds on to whichever token authenticates the create
	// and reuses it minutes later for the root volume, so this is the one
	// call whose token has to outlive its own response.
	if err := g.client.EnsureTokenValidFor(ctx, g.TokenMinValidity); err != nil {
		// A renewal that failed over a token that still works is not a
		// reason to refuse the create — that would make every scale-up
		// depend on Keystone being reachable at that instant, where before
		// this check existed it did not.
		if !errors.Is(err, openstackclient.ErrRenewalDeferred) {
			return "", err
		}

		g.log.Warn("Proceeding with the current Keystone token", "err", err)
	}

	spec := new(ExtCreateOpts)
	err := copier.Copy(spec, &g.ServerSpec)
	if err != nil {
		return "", err
	}

	// copier.Copy is shallow for maps and slices: spec.Metadata,
	// spec.BlockDevice and spec.Networks all still alias g.ServerSpec's
	// backing storage. Every field this function mutates therefore has to
	// be cloned first, or the per-instance edits below leak into the source
	// spec and the next createInstance call inherits them. Networks is
	// handled separately at the port pre-creation loop.
	spec.Metadata = maps.Clone(g.ServerSpec.Metadata)
	spec.BlockDevice = slices.Clone(g.ServerSpec.BlockDevice)

	index := int(g.instanceCounter.Add(1))

	spec.Name = fmt.Sprintf(g.ServerSpec.Name, index)
	if spec.Metadata == nil {
		spec.Metadata = make(map[string]string)
	}
	spec.Metadata[MetadataKey] = g.Name

	// The instance's identity for port bookkeeping: unique to this create,
	// written onto the server here and onto every port pre-created for it
	// below, so the sweep can match the two without going through the
	// server name — which repeats, since the counter above restarts with
	// the process.
	instanceTok, err := newInstanceToken()
	if err != nil {
		return "", err
	}

	spec.Metadata[InstanceMetadataKey] = instanceTok

	var hintOpts servers.SchedulerHintOptsBuilder
	if spec.SchedulerHints != nil {
		hintOpts = spec.SchedulerHints
	}

	imageRef, err := g.resolveImage(ctx)
	if err != nil {
		return "", err
	}

	if imageRef != "" {
		spec.ImageRef = imageRef
	}

	// Recorded per instance because the group's configuration only
	// describes the next create: see ImageMetadataKey. Empty when the
	// instance boots from something other than an image — an existing
	// volume named in block_device_mapping_v2 — where there is no Glance
	// reference to record.
	if spec.ImageRef != "" {
		spec.Metadata[ImageMetadataKey] = spec.ImageRef
	}

	if spec.FlavorName != "" {
		flavorRef, err := g.client.GetFlavorByName(ctx, spec.FlavorName)
		if err != nil {
			return "", err
		}

		spec.FlavorRef = flavorRef

		g.log.Debug("Flavor resolved by name", "flavor_name", spec.FlavorName, "flavor_ref", spec.FlavorRef)
	}

	if g.UseIgnition {
		username, err := g.resolveUsername(g.imgProps.Load())
		if err != nil {
			return "", err
		}

		err = InsertSSHKeyIgn(spec, username, g.sshPubKey, g.log)
		if err != nil {
			return "", err
		}
	}

	// Pre-create Neutron ports for networks that specify a SubnetID.
	// Nova does not support subnet_id directly, so we create a port on the
	// desired subnet and pass the port ID to Nova instead.
	//
	// Build a fresh networks slice rather than mutating spec.Networks in
	// place, for the same aliasing reason as Metadata/BlockDevice above:
	// mutating it would leak per-instance port IDs into the source spec and
	// the next createInstance call would resubmit the stale port.
	var createdPortIDs []string
	networks := slices.Clone(spec.Networks)
	for i, net := range networks {
		if net.SubnetID == "" {
			continue
		}

		port, err := g.createPort(ctx, net, portName(spec.Name, instanceTok), instanceTok, spec.SecurityGroups)
		if err != nil {
			g.cleanupPorts(ctx, createdPortIDs)
			return "", fmt.Errorf("failed to create port for subnet %s: %w", net.SubnetID, err)
		}

		createdPortIDs = append(createdPortIDs, port.ID)
		g.log.Debug("Pre-created port for subnet", "port_id", port.ID, "network_id", net.UUID, "subnet_id", net.SubnetID)

		networks[i] = PluginNetwork{Port: port.ID, Tag: net.Tag}
	}
	spec.Networks = networks

	if g.VolumeSize != 0 && g.VolumeType != "" {
		spec.BlockDevice = append(spec.BlockDevice, servers.BlockDevice{
			BootIndex:           0,
			DeleteOnTermination: true,
			DestinationType:     servers.DestinationVolume,
			SourceType:          servers.SourceImage,
			UUID:                spec.ImageRef,
			VolumeSize:          g.VolumeSize,
			VolumeType:          g.VolumeType,
		})
	}

	srv, err := g.client.CreateServer(ctx, spec, hintOpts)
	if err != nil {
		return g.resolveFailedCreate(ctx, instanceTok, createdPortIDs, err)
	}

	return srv.ID, nil
}

// portCreateTags is what a port pre-created for the instance holding token
// is stamped with: who owns it, which instance it was made for, and when.
// They go on in one PUT, so a port the sweep can see carries all three or
// none. Empty when the plugin may not tag, which turns the sweep off.
func (g *InstanceGroup) portCreateTags(token string) []string {
	if !g.portTagging.Load() {
		return nil
	}

	return append(g.portTags(),
		InstanceMetadataKey+":"+token,
		CreatedTagKey+":"+strconv.FormatInt(time.Now().Unix(), 10))
}

// createPort pre-creates one port for net, tagged if this account is
// allowed to tag.
//
// A cloud can advertise the tag extension and still deny this account the
// write — the extension list says what Neutron implements, policy says who
// may use it, and only an attempt tells them apart. That denial reaches
// here as ErrPortTagsForbidden, and it is permanent: without this, every
// scale-up from now on would create a port, fail to tag it, delete it again
// and report a failed create, with the same answer waiting next time.
//
// So tagging is switched off for the process and the port is created again
// without it. What that costs is the sweep — an untagged port cannot be
// proved to be the plugin's, so orphans stop being reclaimable, exactly as
// on a cloud with no tag extension at all. Said once, at error level,
// because it is a permission an operator can grant.
//
// Only once the port that could not be tagged is gone, though. When the
// compensating delete failed too the port is still there, untagged, and
// switching the sweep off is what would make it unreclaimable for good —
// while a second port went up beside it for the same instance. So that
// error is reported as it stands and the create fails; the downgrade waits
// for an attempt that cleaned up after itself.
func (g *InstanceGroup) createPort(ctx context.Context, net PluginNetwork, name, token string, securityGroups []string) (*ports.Port, error) {
	port, err := g.client.CreatePort(ctx, net.UUID, net.SubnetID, name, g.portDescription(),
		g.portCreateTags(token), securityGroups)
	if err == nil || !errors.Is(err, openstackclient.ErrPortTagsForbidden) {
		return port, err
	}

	if errors.Is(err, openstackclient.ErrUntaggedPortLeft) {
		return nil, err
	}

	g.log.Error("This account may create ports but not tag them, so the plugin cannot prove which ports are its own. "+
		"Continuing without tags: orphaned pre-created ports will not be reclaimed and have to be deleted by hand. "+
		"Granting this account tag access on ports restores it",
		"err", err)

	g.portTagging.Store(false)

	return g.client.CreatePort(ctx, net.UUID, net.SubnetID, name, g.portDescription(), nil, securityGroups)
}

// novaRejectedTheCreate reports whether err is Nova having read the request
// and declined it, as opposed to a failure that leaves the outcome unknown.
//
// A 4xx is an answer: over quota, no such flavor, a spec Nova would not
// take. Nothing was built and nothing will be. Anything else — a timeout, a
// connection dropped mid-flight, a 5xx from Nova or from something between
// here and it — says only that no answer arrived, which is not the same as
// the request not having been carried out.
func novaRejectedTheCreate(err error) bool {
	var unexpected gophercloud.ErrUnexpectedResponseCode
	if !errors.As(err, &unexpected) {
		return false
	}

	return unexpected.Actual >= http.StatusBadRequest && unexpected.Actual < http.StatusInternalServerError
}

// resolveFailedCreate decides what a failed CreateServer actually left
// behind, and returns what createInstance should report.
//
// Deleting the ports is only safe when Nova is known not to have built
// anything. Nova accepts POST /servers and answers before the instance
// reaches a compute node, so a response lost anywhere along the way leaves a
// server that exists, is about to be given these very ports, and whose ID
// the plugin never learned. Deleting them then takes the network away from a
// machine that is booting, and the create is reported as failed while the
// instance runs on unmetered.
//
// The creation token settles it. It went into the server metadata in the
// same call, so the group's own server listing answers whether Nova built
// anything — and if it did, the instance is adopted rather than abandoned:
// it is a perfectly good worker whose acknowledgement went missing.
//
// The listing is retried for a while rather than read once, because a
// server Nova has only just accepted can take a moment to appear in one;
// see defaultCreateReconcileBudget for what a late answer costs.
//
// When the question still cannot be answered — every listing failed, or the
// server never appeared — the ports stay. An unattached port costs an
// address until the next sweep decides about it on the same token, which is
// precisely the case that machinery exists for. Guessing the other way
// costs a broken instance.
func (g *InstanceGroup) resolveFailedCreate(ctx context.Context, token string, portIDs []string, createErr error) (string, error) {
	if novaRejectedTheCreate(createErr) {
		g.cleanupPorts(ctx, portIDs)

		return "", createErr
	}

	id, findErr := g.awaitInstanceByToken(ctx, token)

	switch {
	case findErr != nil:
		g.log.Warn("Could not find out whether the instance was created after all; leaving its pre-created ports in place",
			"ports", len(portIDs), "err", findErr)

	case id != "":
		g.log.Warn("Nova created the instance but its response never arrived; adopting the server rather than reporting a failure",
			"id", id, "err", createErr)

		return id, nil

	case len(portIDs) > 0:
		// Not in the listing, which is the likeliest reading — but Nova
		// lists a server it has only just accepted with a lag of its own,
		// so this is still not proof that nothing was built.
		g.log.Warn("Instance creation failed and no server carried its token within the reconcile budget; "+
			"leaving its pre-created ports for the orphan sweep",
			"ports", len(portIDs), "grace", orphanPortGrace, "err", createErr)
	}

	return "", createErr
}

// defaultCreateReconcileBudget bounds how long resolveFailedCreate keeps
// asking whether an unanswered create built something, and
// defaultCreateReconcileInterval how long it waits between asks.
//
// One listing is not enough. Nova writes the instance before it answers, so
// the usual case resolves on the first attempt — but the failure being
// reconciled is precisely the one where Nova was slow or something between
// here and it dropped the response, and a server accepted a moment ago can
// take a beat to surface in a listing, more so on a cells deployment. Every
// attempt inside the budget is one that avoids the expensive outcome.
//
// Expensive because fleeting does not retract the request behind a create
// that reports failure. provision() leaves it in a.request (it returns early
// on added <= 0) and demand is recomputed from that list alone, clamped only
// against MaxSize — so the next cycle asks for the instance again. The
// server that eventually appears is discovered with a.pending empty and
// booked as CauseUnexpected, never matched to the request it was made for.
// The group settles one instance above what anything asked for: adopted and
// usable, but paid for and unaccounted.
//
// Thirty seconds is long against Nova's write-then-answer ordering and short
// against a scale-up: Increase creates serially, and this only runs on the
// error path of a create that has already failed.
const (
	defaultCreateReconcileBudget   = 30 * time.Second
	defaultCreateReconcileInterval = 3 * time.Second
)

// awaitInstanceByToken keeps asking findInstanceByToken until a server
// carries the token, the budget runs out, or the caller's context ends.
//
// A listing that fails is not the end of it — the next attempt may work, and
// only the outcome of the last one is reported. Nothing here retries a
// server into existence: the answer "no server carries this token" is just
// as final after the budget as before it, and the caller treats both the
// same way, by keeping the ports.
func (g *InstanceGroup) awaitInstanceByToken(ctx context.Context, token string) (string, error) {
	budget := cmp.Or(g.createReconcileBudget, defaultCreateReconcileBudget)
	interval := cmp.Or(g.createReconcileInterval, defaultCreateReconcileInterval)

	pollCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	var lastErr error

	for {
		id, err := g.findInstanceByToken(pollCtx, token)

		lastErr = err
		if err == nil && id != "" {
			return id, nil
		}

		select {
		case <-pollCtx.Done():
			return "", lastErr

		case <-time.After(interval):
		}
	}
}

// findInstanceByToken returns the ID of the group's server carrying token,
// or "" if the group has none. token must be a real creation token: the
// empty string would match every server made before tokens existed.
func (g *InstanceGroup) findInstanceByToken(ctx context.Context, token string) (string, error) {
	instances, err := g.getInstances(ctx)
	if err != nil {
		return "", err
	}

	for _, srv := range instances {
		if srv.Metadata[InstanceMetadataKey] == token {
			return srv.ID, nil
		}
	}

	return "", nil
}

// resolveUsername returns the account an instance is reached as: the
// operator-supplied connector_config.username if set, otherwise the
// os_admin_user of imgProps — the image that instance booted from.
//
// createInstance (which authorizes the plugin's key for this account via
// Ignition) and ConnectInfo (which hands the account to the SSH connector)
// must agree. Resolving in one place keeps them from drifting: previously
// only createInstance applied the os_admin_user fallback, so ConnectInfo
// reported an empty username and every SSH connection failed.
//
// The image comes in as an argument rather than being read from the group
// because the two callers mean different images. createInstance means the
// one it is about to boot; ConnectInfo means the one the instance in front
// of it booted from, which is not the same image once the target of an
// image_name has moved — see imagePropsFor.
func (g *InstanceGroup) resolveUsername(imgProps *openstackclient.ImageProperties) (string, error) {
	if g.settings.Username != "" {
		return g.settings.Username, nil
	}

	// Deliberately no built-in default: unlike EC2 ("ec2-user") or Azure
	// ("azureuser"), OpenStack images have no conventional admin account
	// (core, fedora, ubuntu, cloud-user, ...), so guessing would fail at
	// SSH time with a far less obvious error than this one.
	if imgProps != nil && imgProps.OSAdminUser != "" {
		return imgProps.OSAdminUser, nil
	}

	return "", fmt.Errorf("image properties 'os_admin_user' and 'runners.autoscaler.connector_config.username' missing; ensure one is set")
}

// instanceImageRef reports the Glance reference srv booted from, or "" when
// nothing on the server says.
//
// The plugin's own metadata is asked first because it is the only source
// that covers a volume-booted instance. Nova's srv.Image answers for the
// rest, including instances created before this plugin recorded the
// reference itself, so an upgrade does not have to wait for the fleet to
// turn over.
func instanceImageRef(srv *servers.Server) string {
	if ref := srv.Metadata[ImageMetadataKey]; ref != "" {
		return ref
	}

	if id, ok := srv.Image["id"].(string); ok {
		return id
	}

	return ""
}

// imagePropsFor returns the connection properties of the image srv booted
// from, reading each distinct image once.
//
// Falling back to the group's most recent resolution is what this did for
// every instance before, and it is still right whenever the image has not
// moved. A Glance failure takes that same fallback rather than an error:
// ConnectInfo is on the path of every reconnect, and an instance already
// running should not become unreachable because the image service is
// briefly unavailable.
func (g *InstanceGroup) imagePropsFor(ctx context.Context, srv *servers.Server) *openstackclient.ImageProperties {
	ref := instanceImageRef(srv)
	if ref == "" {
		return g.imgProps.Load()
	}

	g.imagePropsMu.Lock()
	cached, ok := g.imagePropsByRef[ref]
	g.imagePropsMu.Unlock()

	if ok {
		return cached
	}

	props, err := g.client.GetImageProperties(ctx, ref)
	if err != nil {
		g.log.Warn("Could not read the image this instance booted from; using the group's most "+
			"recently resolved image instead, which is wrong if the image has changed since",
			"instance_id", srv.ID, "image_ref", ref, "err", err)

		return g.imgProps.Load()
	}

	g.imagePropsMu.Lock()
	if g.imagePropsByRef == nil {
		g.imagePropsByRef = make(map[string]*openstackclient.ImageProperties)
	}
	g.imagePropsByRef[ref] = props
	g.imagePropsMu.Unlock()

	return props
}

// portCleanupTimeout bounds how long cleanupPorts waits for Nova's
// asynchronous server teardown to release the plugin's pre-created ports
// (see deletePortRetryingConflict). It is a budget for the whole call, not
// per port: the ports of one instance are released by the same background
// teardown at roughly the same moment, so charging each port its own 30s
// only multiplies the worst case without improving the odds.
const portCleanupTimeout = 30 * time.Second

// cleanupPorts deletes the ports of an instance being torn down, waiting out
// Nova's asynchronous release of each one. Deletion failures are never fatal:
// the server they belonged to is already gone, and a leaked port is an
// operator-visible resource, not a broken scaling loop.
func (g *InstanceGroup) cleanupPorts(ctx context.Context, portIDs []string) {
	if len(portIDs) == 0 {
		return
	}

	waitCtx, cancel := context.WithTimeout(ctx, portCleanupTimeout)
	defer cancel()

	g.deletePorts(waitCtx, portIDs, g.deletePortRetryingConflict)
}

// deleteOrphanPorts deletes swept ports, giving each exactly one attempt.
//
// The waiting cleanupPorts does would be actively harmful here. That retry
// loop runs until its context expires, and the sweep's context expires after
// orphanPortSweepBudget for the whole batch — so ten ports Neutron keeps
// answering 409 for would hold all maxConcurrentDeletes slots until the
// budget ran out, and every port behind them would go unattempted. Neutron
// lists in a stable order, so it would be the same ten every sweep, forever:
// a handful of stuck ports would permanently shield an unbounded number of
// real leaks. That is the opposite of what the sweep is for.
//
// One attempt each removes the possibility. Ports that delete disappear from
// the next listing, so the batch shrinks; ports that do not cost one call and
// step aside. A 409 here is not the teardown race cleanupPorts waits out: it
// is the cloud saying the port is bound after all — either it was taken
// between the listing and the delete, or the binding confirmDetachedPorts
// could not find a server for is real. Both make it live and not the
// sweep's to take, and the next sweep will look again.
func (g *InstanceGroup) deleteOrphanPorts(ctx context.Context, portIDs []string) {
	g.deletePorts(ctx, portIDs, func(ctx context.Context, portID string) error {
		err := g.client.DeletePort(ctx, portID)
		switch {
		case err == nil, gophercloud.ResponseCodeIs(err, http.StatusNotFound):
			return nil
		case gophercloud.ResponseCodeIs(err, http.StatusConflict):
			g.log.Debug("Orphaned port is in use again; leaving it for the next sweep", "port_id", portID)

			return nil
		default:
			return err
		}
	})
}

// deletePorts runs deletePort over portIDs, logging failures. It returns
// when every port has been attempted or ctx is done, whichever comes first.
//
// A fixed pool rather than a goroutine per port with a semaphore in front
// of it. Both bound what reaches Neutron, but only this one bounds what the
// runner allocates: an instance contributes one or two ports, while the
// orphan sweep can arrive with every leaked port in the project at once,
// and standing up thousands of goroutines to have all but ten of them block
// immediately is work done for nothing at the moment the process is already
// in trouble.
func (g *InstanceGroup) deletePorts(ctx context.Context, portIDs []string, deletePort func(context.Context, string) error) {
	if len(portIDs) == 0 {
		return
	}

	jobs := make(chan string)

	var wg sync.WaitGroup

	for range min(maxConcurrentDeletes, len(portIDs)) {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for portID := range jobs {
				if err := deletePort(ctx, portID); err != nil {
					g.log.Error("Failed to clean up port", "port_id", portID, "err", err)
				}
			}
		}()
	}

	for _, portID := range portIDs {
		select {
		case jobs <- portID:
		case <-ctx.Done():
			// Out of time. Whatever is left goes unattempted, which for
			// both callers is the right answer: the sweep will list again
			// in five minutes, and a teardown that has run out of budget
			// has nothing better to do either.
			close(jobs)
			wg.Wait()

			return
		}
	}

	close(jobs)
	wg.Wait()
}

// deletePortRetryingConflict deletes a pre-created port, retrying while
// Neutron reports it as still owned by a device. It retries until ctx is
// done, so callers are responsible for bounding it — cleanupPorts does that
// with portCleanupTimeout.
//
// DELETE /servers/{id} answers before the server is actually gone: Nova
// marks it "deleting" and detaches its ports in the background. A port we
// pre-created and handed to Nova at boot is still owned by that
// still-deleting server for a window after the call returns, so an
// immediate DeletePort races that teardown and fails with 409 Conflict.
// Poll until Neutron releases the port, treating 404 (already gone — Nova's
// own cleanup or a previous attempt beat us to it) as success.
func (g *InstanceGroup) deletePortRetryingConflict(ctx context.Context, portID string) error {
	return gophercloud.WaitFor(ctx, func(ctx context.Context) (bool, error) {
		err := g.client.DeletePort(ctx, portID)
		switch {
		case err == nil:
			return true, nil
		case gophercloud.ResponseCodeIs(err, http.StatusNotFound):
			return true, nil
		case gophercloud.ResponseCodeIs(err, http.StatusConflict):
			return false, nil
		default:
			return true, err
		}
	})
}

// ConnectInfo returns the address, account and credentials the runner needs to
// open a connection to an instance. OS and architecture come
// from the connector config, or else from the image the instance booted from.
func (g *InstanceGroup) ConnectInfo(ctx context.Context, instanceID string) (provider.ConnectInfo, error) {
	srv, err := g.client.GetServer(ctx, instanceID)
	if err != nil {
		return provider.ConnectInfo{}, fmt.Errorf("failed to get server %s: %w", instanceID, err)
	}

	if srv.Status != "ACTIVE" {
		return provider.ConnectInfo{}, fmt.Errorf("instance status is not active: %s", srv.Status)
	}

	// An explicitly configured accessIPv4 is the operator telling us which
	// address to use, so it wins for both endpoints.
	internalAddr, externalAddr := srv.AccessIPv4, srv.AccessIPv4
	if srv.AccessIPv4 == "" {
		netAddrs, err := extractAddresses(srv)
		if err != nil {
			return provider.ConnectInfo{}, err
		}

		internalAddr, externalAddr = selectConnectAddresses(netAddrs)
		g.log.Debug("Use address", "internal_addr", internalAddr, "external_addr", externalAddr)
	}

	info := provider.ConnectInfo{
		ConnectorConfig: g.settings.ConnectorConfig,
		ID:              instanceID,
		InternalAddr:    internalAddr,
		ExternalAddr:    externalAddr,
	}

	// The image this instance booted from, which is not necessarily the one
	// the next create will use: see ImageMetadataKey. Everything below that
	// describes how to reach the machine — the account, the protocol, the
	// OS, the architecture — comes from it.
	//
	// It can still be nil, for an instance that records no image and a
	// group whose own resolution never succeeded (see initImageProperties).
	// The OS and arch defaults below cover that; the username does not, and
	// resolveUsername refuses rather than guess.
	imgProps := g.imagePropsFor(ctx, srv)

	// The connector passes this straight to ssh.ClientConfig.User, so an
	// empty value fails authentication rather than defaulting to anything.
	info.Username, err = g.resolveUsername(imgProps)
	if err != nil {
		return provider.ConnectInfo{}, err
	}

	// Protocol/OS/Arch come from runners.autoscaler.connector_config
	// (g.settings.ConnectorConfig, already copied into info above) when the
	// operator set them explicitly; everything below only fills in values
	// info doesn't already have, the same precedence resolveUsername
	// already applies to Username.
	if imgProps != nil {
		switch imgProps.OSType {
		case "", "linux":
			if info.Protocol == "" {
				info.Protocol = provider.ProtocolSSH
			}
			if info.OS == "" {
				info.OS = "linux"
			}

		case "windows":
			g.log.Warn("Windows not really supported by the plugin.")
			if info.Protocol == "" {
				info.Protocol = provider.ProtocolWinRM
			}
			if info.OS == "" {
				info.OS = imgProps.OSType
			}

		default:
			g.log.Warn("Unknown image os_type", "os_type", imgProps.OSType)
			if info.OS == "" {
				info.OS = imgProps.OSType
			}
		}

		switch imgProps.Architecture {
		case "", "x86_64":
			if info.Arch == "" {
				info.Arch = "amd64"
			}

		case "aarch64":
			if info.Arch == "" {
				info.Arch = "arm64"
			}

		default:
			g.log.Warn("Unknown image arch", "arch", imgProps.Architecture)
		}
	} else {
		// default to linux on amd64
		if info.OS == "" {
			info.OS = "linux"
		}
		if info.Arch == "" {
			info.Arch = "amd64"
		}
	}

	if info.Protocol == "" {
		info.Protocol = provider.ProtocolSSH
	}

	return info, nil
}

// Heartbeat reports whether instanceID is still a usable Nova instance. The
// runner calls this before dispatching work to an instance it already
// believes is running, so it deliberately checks only server status —
// nothing as slow as an SSH probe.
//
// The provider.ErrInstanceUnhealthy wrapping is for local callers and tests
// only: fleeting's gRPC server returns this as a bare codes.Unknown status
// carrying just the message text, so errors.Is cannot match the sentinel
// across the plugin boundary. Any non-nil error already reads as unhealthy
// there — the wrapping exists so the reason survives in the message.
func (g *InstanceGroup) Heartbeat(ctx context.Context, instanceID string) error {
	srv, err := g.client.GetServer(ctx, instanceID)
	if err != nil {
		// A server Nova no longer knows about is unhealthy, not an API
		// failure — distinguish it so the runner stops scheduling onto it
		// instead of treating the lookup as a transient error.
		if gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
			return fmt.Errorf("%w: server %s no longer exists", provider.ErrInstanceUnhealthy, instanceID)
		}

		return fmt.Errorf("failed to get server %s: %w", instanceID, err)
	}

	if srv.Status != "ACTIVE" {
		return fmt.Errorf("%w: status is %s", provider.ErrInstanceUnhealthy, srv.Status)
	}

	return nil
}

// Suspend is unimplemented: Init never advertises
// provider.CapabilitySuspendResume, so the runner's provisioner never calls
// this — it only forwards Suspend/Resume requests to plugins that opted in.
func (g *InstanceGroup) Suspend(_ context.Context, _ []string) (succeeded []string, err error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

// Resume is unimplemented; see Suspend.
func (g *InstanceGroup) Resume(_ context.Context, _ []string) (succeeded []string, err error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

// Shutdown is a no-op: instances outlive the plugin process and are reclaimed
// by the runner through Decrease, not at shutdown.
func (g *InstanceGroup) Shutdown(_ context.Context) error {
	return nil
}
