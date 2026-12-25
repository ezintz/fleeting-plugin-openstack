package fpoc

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/ports"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"github.com/ezintz/fleeting-plugin-openstack/internal/openstackclient"
)

// fakeClient is a hand-rolled mock of openstackclient.Client for unit
// testing createInstance. Only the methods exercised by the tests have
// meaningful behaviour; the rest satisfy the interface with zero values.
//
// Decrease deletes instances concurrently and cleanupPorts deletes an
// instance's ports concurrently, so every method that records a call or
// touches the shared maps holds mu.
type fakeClient struct {
	nextPortID   atomic.Int64
	nextServerID atomic.Int64

	mu                sync.Mutex
	createPortCalls   []createPortCall
	createServerCalls []createServerCall
	deletePortCalls   []string
	deleteServerCalls []string

	createServerErr error
	getServerErr    error

	// createServerFunc, when set, is consulted on every CreateServer call,
	// so a test can fail one create out of several.
	createServerFunc func() error

	// consoleOutput is what ShowServerConsoleOutput returns, so Update
	// tests can present boot-completion markers.
	consoleOutput string

	// listPortsByDeviceIDErr makes ListPortsByDeviceID fail, which
	// deleteInstance has to survive.
	listPortsByDeviceIDErr error

	// flavorRef and flavorErr answer GetFlavorByName, and flavorNames
	// records the names it was asked for.
	flavorRef   string
	flavorErr   error
	flavorNames []string

	// getServerFunc, when set, answers GetServer per server ID — lets the
	// sweep's check on a port's recorded binding see a server Nova has
	// forgotten (404) next to one it still has.
	getServerFunc func(serverID string) (*servers.Server, error)

	// deleteServerFunc, when set, overrides DeleteServer's return value —
	// lets tests simulate DeleteServer failing (e.g. for the Update
	// self-heal path) or a 404 (already gone).
	deleteServerFunc func(serverID string) error

	// deletePortFunc, when set, overrides DeletePort's return value — lets
	// tests simulate Neutron's 409 conflict / 404 not-found responses
	// during the Nova server-teardown race.
	deletePortFunc func(portID string) error

	// createdPortsByID and portsByDevice track the port<->server
	// association CreatePort/CreateServer establish, so ListPortsByDeviceID
	// can answer Decrease's pre-deletion port lookup like the real API does.
	createdPortsByID map[string]ports.Port
	portsByDevice    map[string][]ports.Port

	// server, when set, is returned by GetServer — lets ConnectInfo tests
	// present an instance that has reached ACTIVE with an address.
	server *servers.Server

	// listServersResult, when set, is returned by ListServers — lets Update
	// tests present a group's current instances.
	listServersResult []servers.Server

	// listServersFunc, when set, answers ListServers instead — for the
	// cases where what Nova reports depends on what the plugin has just
	// done, such as a create whose response was lost.
	listServersFunc func() []servers.Server

	// listServersErr and consoleOutputErr, when set, make ListServers /
	// ShowServerConsoleOutput fail — the two API failures Update has to
	// treat differently (fatal to the cycle vs. per-instance).
	listServersErr   error
	consoleOutputErr error

	// listPortsByTagsResult and listPortsByTagsErr drive the orphan-port
	// sweep: the ports the project currently holds, or the failure the sweep
	// has to survive.
	listPortsByTagsResult []ports.Port
	listPortsByTagsErr    error

	// listPortsByTagsCalls counts the sweep's port listings, so tests can
	// assert it is throttled rather than run on every Update.
	listPortsByTagsCalls int

	// listPortsByTagsDeadline and listPortsByTagsHadDeadline record the
	// deadline the sweep's listing ran under, so a test can prove it does
	// not inherit the provisioner's undelimited context.
	listPortsByTagsDeadline    time.Time
	listPortsByTagsHadDeadline bool

	// portTagsUnsupported and supportsPortTagsErr stand for a cloud without
	// Neutron's tag extension, and for a failure asking about it.
	portTagsUnsupported bool
	supportsPortTagsErr error

	// supportsPortTagsDeadline and supportsPortTagsHadDeadline record the
	// deadline Init's extension probe ran under, so a test can prove
	// startup cannot hang on it.
	supportsPortTagsDeadline    time.Time
	supportsPortTagsHadDeadline bool

	// listPortsByDescriptionResult and listPortsByDescriptionErr drive the
	// startup report on ports older plugin versions left behind.
	listPortsByDescriptionResult []ports.Port
	listPortsByDescriptionErr    error

	// ensureTokenValidForCalls records the minimum validity createInstance
	// demanded before each create, and ensureTokenValidForErr makes the
	// renewal fail.
	ensureTokenValidForCalls []time.Duration
	ensureTokenValidForErr   error

	// cannotRenewToken and tokenLifetime drive the Init-time warnings about
	// a token_min_validity that cannot take effect. A zero tokenLifetime
	// stands for a cloud whose token expiry the plugin cannot read.
	cannotRenewToken bool
	tokenLifetime    time.Duration

	// createPortErr, when set, makes CreatePort fail — the case where the
	// plugin may or may not have left a port behind in Neutron.
	createPortErr error

	// createPortErrAfter, when non-zero, makes CreatePort fail from that
	// call onwards — an instance whose second port cannot be made, with
	// the first already created.
	createPortErrAfter int

	// refuseTags stands for a cloud that implements port tags but denies
	// this account the write: creating a port works, tagging one does not.
	refuseTags bool

	// refuseTagsCleanupFails is the same denial with the compensating
	// delete failing as well, so the untagged port is still in Neutron
	// when the error comes back.
	refuseTagsCleanupFails bool

	// imagePropsFor answers a lookup by Glance reference for that specific
	// image, standing for a cloud holding more than one — the case where
	// instances of one group booted from different images. Falls through
	// to imageProps when the reference is not listed.
	imagePropsFor map[string]*openstackclient.ImageProperties

	// imagePropsRefs records every reference GetImageProperties was asked
	// about, in order, so a test can see both which image was resolved and
	// how often.
	imagePropsRefs []string

	// imageProps is what every image lookup reports back, and imageRef
	// what the two indirect forms resolve to. imagePropsErr fails a lookup
	// by image_ref, imageLookupErr one by name or metadata key, and
	// imageLookups counts how many indirect lookups were made.
	imageProps     *openstackclient.ImageProperties
	imageRef       string
	imagePropsErr  error
	imageLookupErr error
	imageLookups   int

	// imageLookupKeys records the name or metadata key of each indirect
	// lookup, prefixed with which of the two it was.
	imageLookupKeys []string
}

type createPortCall struct {
	NetworkID, SubnetID, Name, Description string
	Tags, SecurityGroups                   []string
}

type createServerCall struct {
	SpecMap  map[string]interface{}
	HintOpts servers.SchedulerHintOptsBuilder
}

func newFakeClient() *fakeClient { return &fakeClient{} }

func (f *fakeClient) CreatePort(_ context.Context, networkID, subnetID, name, description string, tags, securityGroups []string) (*ports.Port, error) {
	if f.createPortErr != nil {
		return nil, f.createPortErr
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.createPortErrAfter > 0 && len(f.createPortCalls) >= f.createPortErrAfter-1 {
		f.createPortCalls = append(f.createPortCalls, createPortCall{networkID, subnetID, name, description, tags, securityGroups})

		return nil, errors.New("neutron refused the port")
	}

	if (f.refuseTags || f.refuseTagsCleanupFails) && len(tags) > 0 {
		// As the real client reports it: the port was made, the tag write
		// was refused, and the port has been removed again.
		f.createPortCalls = append(f.createPortCalls, createPortCall{networkID, subnetID, name, description, tags, securityGroups})

		err := fmt.Errorf("%w: failed to tag port: policy does not allow this", openstackclient.ErrPortTagsForbidden)
		if f.refuseTagsCleanupFails {
			err = fmt.Errorf("%w: %w, and removing the untagged port failed too: neutron said no",
				openstackclient.ErrUntaggedPortLeft, err)
		}

		return nil, err
	}

	id := fmt.Sprintf("port-%d", f.nextPortID.Add(1))
	f.createPortCalls = append(f.createPortCalls, createPortCall{networkID, subnetID, name, description, tags, securityGroups})
	p := ports.Port{ID: id, NetworkID: networkID, Name: name, Description: description, Tags: tags}
	if f.createdPortsByID == nil {
		f.createdPortsByID = make(map[string]ports.Port)
	}
	f.createdPortsByID[id] = p
	return &p, nil
}

func (f *fakeClient) CreateServer(_ context.Context, spec servers.CreateOptsBuilder, hintOpts servers.SchedulerHintOptsBuilder) (*servers.Server, error) {
	if f.createServerErr != nil {
		return nil, f.createServerErr
	}
	if f.createServerFunc != nil {
		if err := f.createServerFunc(); err != nil {
			return nil, err
		}
	}
	sm, err := spec.ToServerCreateMap()
	if err != nil {
		return nil, err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.createServerCalls = append(f.createServerCalls, createServerCall{sm, hintOpts})

	id := fmt.Sprintf("server-%d", f.nextServerID.Add(1))
	for _, portID := range extractPortRefs(sm) {
		if p, ok := f.createdPortsByID[portID]; ok {
			if f.portsByDevice == nil {
				f.portsByDevice = make(map[string][]ports.Port)
			}
			f.portsByDevice[id] = append(f.portsByDevice[id], p)
		}
	}

	return &servers.Server{ID: id}, nil
}

func (f *fakeClient) DeletePort(_ context.Context, portID string) error {
	f.mu.Lock()
	f.deletePortCalls = append(f.deletePortCalls, portID)
	deletePortFunc := f.deletePortFunc
	f.mu.Unlock()

	if deletePortFunc != nil {
		return deletePortFunc(portID)
	}
	return nil
}

func (f *fakeClient) GetImageProperties(_ context.Context, imageRef string) (*openstackclient.ImageProperties, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.imagePropsRefs = append(f.imagePropsRefs, imageRef)

	if f.imagePropsErr != nil {
		return nil, f.imagePropsErr
	}

	if props, ok := f.imagePropsFor[imageRef]; ok {
		return props, nil
	}

	return f.imageOrEmpty(), nil
}

func (f *fakeClient) GetImageByName(_ context.Context, imageName string) (string, *openstackclient.ImageProperties, error) {
	return f.lookupImage("name:" + imageName)
}

func (f *fakeClient) GetImageByMetadata(_ context.Context, metadataKey string) (string, *openstackclient.ImageProperties, error) {
	return f.lookupImage("metadata:" + metadataKey)
}

func (f *fakeClient) lookupImage(key string) (string, *openstackclient.ImageProperties, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.imageLookups++
	f.imageLookupKeys = append(f.imageLookupKeys, key)

	if f.imageLookupErr != nil {
		return "", nil, f.imageLookupErr
	}

	return f.imageRef, f.imageOrEmpty(), nil
}

// imageOrEmpty stands in for a Glance image with no interesting properties,
// which is what the tests that never look at them want. Callers hold f.mu.
func (f *fakeClient) imageOrEmpty() *openstackclient.ImageProperties {
	if f.imageProps != nil {
		return f.imageProps
	}

	return &openstackclient.ImageProperties{}
}

func (f *fakeClient) GetFlavorByName(_ context.Context, flavorName string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.flavorNames = append(f.flavorNames, flavorName)

	return f.flavorRef, f.flavorErr
}
func (f *fakeClient) ShowServerConsoleOutput(_ context.Context, _ string) (string, error) {
	if f.consoleOutputErr != nil {
		return "", f.consoleOutputErr
	}
	return f.consoleOutput, nil
}
func (f *fakeClient) GetServer(_ context.Context, serverID string) (*servers.Server, error) {
	if f.getServerFunc != nil {
		return f.getServerFunc(serverID)
	}
	if f.getServerErr != nil {
		return nil, f.getServerErr
	}
	if f.server != nil {
		return f.server, nil
	}
	return &servers.Server{}, nil
}
func (f *fakeClient) ListServers(_ context.Context) ([]servers.Server, error) {
	if f.listServersErr != nil {
		return nil, f.listServersErr
	}
	if f.listServersFunc != nil {
		return f.listServersFunc(), nil
	}
	return f.listServersResult, nil
}

// lastInstanceToken pulls the creation token out of the tags the plugin
// asked for on the port it pre-created most recently — the same token it
// puts into the server metadata in the create that follows.
func lastInstanceToken(t *testing.T, f *fakeClient) string {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()

	require.NotEmpty(t, f.createPortCalls, "no port has been pre-created yet")

	token := instanceToken(ports.Port{Tags: f.createPortCalls[len(f.createPortCalls)-1].Tags})
	require.NotEmpty(t, token, "the pre-created port carries no creation token")

	return token
}

func (f *fakeClient) DeleteServer(_ context.Context, serverID string) error {
	f.mu.Lock()
	f.deleteServerCalls = append(f.deleteServerCalls, serverID)
	deleteServerFunc := f.deleteServerFunc
	f.mu.Unlock()

	if deleteServerFunc != nil {
		return deleteServerFunc(serverID)
	}
	return nil
}

func (f *fakeClient) ListPortsByTags(ctx context.Context, tags []string) ([]ports.Port, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.listPortsByTagsCalls++
	f.listPortsByTagsDeadline, f.listPortsByTagsHadDeadline = ctx.Deadline()

	if f.listPortsByTagsErr != nil {
		return nil, f.listPortsByTagsErr
	}

	// Mirror Neutron's server-side AND filter over tags.
	var out []ports.Port

	for _, p := range f.listPortsByTagsResult {
		if hasAllTags(p, tags) {
			out = append(out, p)
		}
	}

	return out, nil
}

func (f *fakeClient) SupportsPortTags(ctx context.Context) (bool, error) {
	f.mu.Lock()
	f.supportsPortTagsDeadline, f.supportsPortTagsHadDeadline = ctx.Deadline()
	f.mu.Unlock()

	return !f.portTagsUnsupported, f.supportsPortTagsErr
}

func (f *fakeClient) ListPortsByDescription(_ context.Context, description string) ([]ports.Port, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	// Mirror Neutron's server-side exact-match filter.
	var out []ports.Port

	for _, p := range f.listPortsByDescriptionResult {
		if p.Description == description {
			out = append(out, p)
		}
	}

	return out, f.listPortsByDescriptionErr
}

// ListPortsByName only matters to the real client, which uses it to recover
// a port whose create response was lost; the provider never calls it.
func (f *fakeClient) ListPortsByName(_ context.Context, _ string) ([]ports.Port, error) {
	return nil, nil
}

func (f *fakeClient) ListPortsByDeviceID(_ context.Context, deviceID string) ([]ports.Port, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.listPortsByDeviceIDErr != nil {
		return nil, f.listPortsByDeviceIDErr
	}

	return f.portsByDevice[deviceID], nil
}

func (f *fakeClient) EnsureTokenValidFor(_ context.Context, minValidity time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.ensureTokenValidForCalls = append(f.ensureTokenValidForCalls, minValidity)

	return f.ensureTokenValidForErr
}

func (f *fakeClient) CanRenewToken() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return !f.cannotRenewToken
}

func (f *fakeClient) TokenValidFor() (time.Duration, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.tokenLifetime == 0 {
		return 0, false
	}

	return f.tokenLifetime, true
}

func (f *fakeClient) tokenChecks() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.ensureTokenValidForCalls)
}

// deletedServers returns the recorded DeleteServer calls, sorted so tests
// can assert on them regardless of the order concurrent deletes finished in.
func (f *fakeClient) deletedServers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := slices.Clone(f.deleteServerCalls)
	slices.Sort(out)

	return out
}

// deletedPorts returns the recorded DeletePort calls, sorted; see
// deletedServers.
func (f *fakeClient) deletedPorts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := slices.Clone(f.deletePortCalls)
	slices.Sort(out)

	return out
}

// extractPortRefs pulls the per-network "port" values out of a CreateServer
// payload. ToServerCreateMap returns a heterogeneous map[string]any (the
// networks slice keeps its concrete []servers.Network type rather than
// []interface{}), so we round-trip through JSON to get a uniformly-typed
// structure to walk.
func extractPortRefs(specMap map[string]interface{}) []string {
	raw, err := json.Marshal(specMap)
	if err != nil {
		return nil
	}
	var parsed struct {
		Server struct {
			Networks []map[string]string `json:"networks"`
		} `json:"server"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	out := make([]string, 0, len(parsed.Server.Networks))
	for _, n := range parsed.Server.Networks {
		if p, ok := n["port"]; ok {
			out = append(out, p)
		}
	}
	return out
}

// newTestGroup builds an InstanceGroup wired to fc, with reasonable
// defaults for fields createInstance touches.
func newTestGroup(fc *fakeClient, networks []PluginNetwork) *InstanceGroup {
	g := &InstanceGroup{
		Name: "test-asg",
		ServerSpec: ExtCreateOpts{
			CreateOpts: servers.CreateOpts{
				Name:      "vm-%d",
				ImageRef:  "image-uuid",
				FlavorRef: "flavor-uuid",
			},
			Networks: networks,
		},
		client: fc,
		log:    hclog.NewNullLogger(),

		// The reconcile poll is the one place a create failure costs real
		// time. Production waits seconds between listings because Nova
		// takes that long to settle; the fake answers instantly, so a
		// millisecond covers the same number of attempts.
		createReconcileBudget:   10 * time.Millisecond,
		createReconcileInterval: time.Millisecond,
	}

	// Init decides this against the cloud; the fake stands for one that
	// supports port tags, which is what makes the sweep run at all.
	g.portTagging.Store(true)

	return g
}

// serverNameFromCall pulls the "name" the plugin sent to Nova out of the
// captured create payload.
func serverNameFromCall(t *testing.T, call createServerCall) string {
	t.Helper()
	srv, ok := call.SpecMap["server"].(map[string]interface{})
	require.True(t, ok, "create payload has no server map")
	name, ok := srv["name"].(string)
	require.True(t, ok, "create payload has no server name")
	return name
}

// portRefsFromCall extracts the per-network "port" values from the
// CreateServer payload captured by the test fake. ToServerCreateMap
// returns a heterogeneous map[string]any (the networks slice keeps its
// concrete []servers.Network type rather than []interface{}), so we
// round-trip through JSON to get a uniformly-typed structure to walk.
func portRefsFromCall(t *testing.T, call createServerCall) []string {
	t.Helper()
	return extractPortRefs(call.SpecMap)
}

// Regression test for the shared-slice bug: createInstance used to mutate
// g.ServerSpec.Networks in place, so the second call resubmitted the
// previous call's port and got 409 / 400 from Nova. This test fails on
// the pre-fix code and passes once spec.Networks is rebuilt fresh.
func TestCreateInstance_SubnetIDFreshPortPerCall(t *testing.T) {
	assert := assert.New(t)

	fc := newFakeClient()
	g := newTestGroup(fc, []PluginNetwork{
		{UUID: "network-uuid", SubnetID: "subnet-uuid"},
	})

	id1, err := g.createInstance(t.Context())
	assert.NoError(err)
	assert.Equal("server-1", id1)
	require.Len(t, fc.createPortCalls, 1, "first call should pre-create one port")
	assert.Equal("subnet-uuid", fc.createPortCalls[0].SubnetID)

	id2, err := g.createInstance(t.Context())
	assert.NoError(err)
	assert.Equal("server-2", id2)
	require.Len(t, fc.createPortCalls, 2, "second call should also pre-create a fresh port — if this is 1, the source spec was mutated and SubnetID got dropped")
	assert.Equal("subnet-uuid", fc.createPortCalls[1].SubnetID)

	assert.Equal("subnet-uuid", g.ServerSpec.Networks[0].SubnetID, "g.ServerSpec.Networks must not be mutated")
	assert.Empty(g.ServerSpec.Networks[0].Port, "g.ServerSpec.Networks must not be mutated")

	require.Len(t, fc.createServerCalls, 2)
	ports1 := portRefsFromCall(t, fc.createServerCalls[0])
	ports2 := portRefsFromCall(t, fc.createServerCalls[1])
	require.Len(t, ports1, 1)
	require.Len(t, ports2, 1)
	assert.Equal("port-1", ports1[0])
	assert.Equal("port-2", ports2[0])
	assert.NotEqual(ports1[0], ports2[0], "each createInstance call must attach a distinct pre-created port")
}

func TestCreateInstance_NoSubnetIDSkipsPortPreCreation(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, []PluginNetwork{
		{UUID: "network-uuid"},
	})

	id, err := g.createInstance(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, "server-1", id)
	assert.Empty(t, fc.createPortCalls, "no SubnetID -> no port pre-creation")
	assert.Empty(t, fc.deletePortCalls, "nothing to clean up")
}

func TestCreateInstance_MixedNetworksOnlyPreCreatesForSubnetEntries(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, []PluginNetwork{
		{UUID: "net-a"},                       // Nova-managed, no port pre-creation
		{UUID: "net-b", SubnetID: "subnet-b"}, // pinned via pre-created port
		{UUID: "net-c", SubnetID: "subnet-c"}, // pinned via pre-created port
	})

	_, err := g.createInstance(t.Context())
	assert.NoError(t, err)
	require.Len(t, fc.createPortCalls, 2)
	assert.Equal(t, "subnet-b", fc.createPortCalls[0].SubnetID)
	assert.Equal(t, "subnet-c", fc.createPortCalls[1].SubnetID)
}

func TestCreateInstance_SubnetIDPortInheritsSecurityGroups(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, []PluginNetwork{
		{UUID: "n", SubnetID: "s"},
	})
	g.ServerSpec.SecurityGroups = []string{"sg-uuid-1", "sg-uuid-2"}

	_, err := g.createInstance(t.Context())
	assert.NoError(t, err)
	require.Len(t, fc.createPortCalls, 1)
	assert.Equal(t, []string{"sg-uuid-1", "sg-uuid-2"}, fc.createPortCalls[0].SecurityGroups,
		"pre-created port must inherit server_spec.security_groups, otherwise the worker boots with only the tenant default group")
}

func TestCreateInstance_SubnetIDPortNoSecurityGroupsWhenUnset(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, []PluginNetwork{
		{UUID: "n", SubnetID: "s"},
	})
	// g.ServerSpec.SecurityGroups intentionally left nil — Neutron will
	// fall back to the tenant default and we should not over-specify.

	_, err := g.createInstance(t.Context())
	assert.NoError(t, err)
	require.Len(t, fc.createPortCalls, 1)
	assert.Nil(t, fc.createPortCalls[0].SecurityGroups,
		"when no security_groups are configured the plugin must not pass an empty list (which would mean 'attach no SGs at all')")
}

// An image_name is expected to move: republishing a worker image under the
// same name is how a fleet is updated. Instances booted before the move are
// still running the old image and still have to be reached as its admin
// user — but the group cached only whichever image the last create
// resolved, and handed that to every instance it was asked about.
func TestConnectInfo_UsesTheImageTheInstanceActuallyBootedFrom(t *testing.T) {
	fc := newFakeClient()
	fc.server = &servers.Server{
		ID:         "server-1",
		Status:     "ACTIVE",
		AccessIPv4: "10.0.0.5",
		Metadata:   map[string]string{ImageMetadataKey: "image-old"},
	}
	fc.imagePropsFor = map[string]*openstackclient.ImageProperties{
		"image-old": {OSAdminUser: "debian", Architecture: "aarch64"},
	}

	g := newTestGroup(fc, nil)
	g.settings = provider.Settings{}
	// What the group would boot next, and what every instance used to be
	// described with.
	g.imgProps.Store(&openstackclient.ImageProperties{OSAdminUser: "ubuntu", Architecture: "x86_64"})

	info, err := g.ConnectInfo(t.Context(), "server-1")
	require.NoError(t, err)

	assert.Equal(t, "debian", info.Username, "the new image's user cannot log in to the old one")
	assert.Equal(t, "arm64", info.Arch)
}

// Nova answers the same question for an instance created before the plugin
// started recording it, so an upgrade does not have to wait for the fleet
// to turn over. It is second because it is empty for a volume-booted
// server, which is every instance once volume_size/volume_type is set.
func TestConnectInfo_FallsBackToNovasImageForAnInstanceWithoutTheMarker(t *testing.T) {
	fc := newFakeClient()
	fc.server = &servers.Server{
		ID:         "server-1",
		Status:     "ACTIVE",
		AccessIPv4: "10.0.0.5",
		Image:      map[string]any{"id": "image-old"},
	}
	fc.imagePropsFor = map[string]*openstackclient.ImageProperties{
		"image-old": {OSAdminUser: "debian"},
	}

	g := newTestGroup(fc, nil)
	g.settings = provider.Settings{}
	g.imgProps.Store(&openstackclient.ImageProperties{OSAdminUser: "ubuntu"})

	info, err := g.ConnectInfo(t.Context(), "server-1")
	require.NoError(t, err)

	assert.Equal(t, "debian", info.Username)
}

// A volume-booted instance from before the marker existed says nothing
// about its image either way, and the group's own resolution is still the
// best answer available — the behaviour every instance used to get.
func TestConnectInfo_FallsBackToTheGroupImageWhenTheServerNamesNoImage(t *testing.T) {
	fc := newFakeClient()
	fc.server = &servers.Server{ID: "server-1", Status: "ACTIVE", AccessIPv4: "10.0.0.5"}

	g := newTestGroup(fc, nil)
	g.settings = provider.Settings{}
	g.imgProps.Store(&openstackclient.ImageProperties{OSAdminUser: "ubuntu"})

	info, err := g.ConnectInfo(t.Context(), "server-1")
	require.NoError(t, err)

	assert.Equal(t, "ubuntu", info.Username)
	assert.Empty(t, fc.imagePropsRefs, "there was no reference to look up")
}

// ConnectInfo runs on every reconnect, so the lookup behind it is read once
// per image rather than once per call.
func TestConnectInfo_ReadsEachImageOnce(t *testing.T) {
	fc := newFakeClient()
	fc.server = &servers.Server{
		ID:         "server-1",
		Status:     "ACTIVE",
		AccessIPv4: "10.0.0.5",
		Metadata:   map[string]string{ImageMetadataKey: "image-old"},
	}
	fc.imagePropsFor = map[string]*openstackclient.ImageProperties{
		"image-old": {OSAdminUser: "debian"},
	}

	g := newTestGroup(fc, nil)
	g.settings = provider.Settings{}

	for range 3 {
		_, err := g.ConnectInfo(t.Context(), "server-1")
		require.NoError(t, err)
	}

	assert.Equal(t, []string{"image-old"}, fc.imagePropsRefs)
}

// An instance that is already running must not become unreachable because
// Glance is briefly unavailable. The group's own image is the answer this
// gave before instances were resolved individually, and it is still right
// whenever the image has not moved.
func TestConnectInfo_FallsBackToTheGroupImageWhenGlanceFails(t *testing.T) {
	fc := newFakeClient()
	fc.server = &servers.Server{
		ID:         "server-1",
		Status:     "ACTIVE",
		AccessIPv4: "10.0.0.5",
		Metadata:   map[string]string{ImageMetadataKey: "image-old"},
	}
	fc.imagePropsErr = errors.New("glance is having a moment")

	g := newTestGroup(fc, nil)
	g.settings = provider.Settings{}
	g.imgProps.Store(&openstackclient.ImageProperties{OSAdminUser: "ubuntu"})
	sink := newLogSink()
	g.log = sink.logger

	info, err := g.ConnectInfo(t.Context(), "server-1")
	require.NoError(t, err)

	assert.Equal(t, "ubuntu", info.Username)
	assert.Contains(t, sink.String(), "image has changed", "the fallback can be wrong, so say so")
}

// The reference has to be recorded per instance, because the group's
// configuration only ever describes the next create. Nova reports no image
// at all for a volume-booted server, so this is the only source that
// covers one — and unlike anything held in memory, it survives a restart.
func TestCreateInstance_RecordsTheImageItBootedFrom(t *testing.T) {
	fc := newFakeClient()
	fc.imageRef = "image-of-the-day"

	g := newTestGroup(fc, nil)
	g.ServerSpec = ExtCreateOpts{ImageName: "worker-image"}

	_, err := g.createInstance(t.Context())
	require.NoError(t, err)

	require.Len(t, fc.createServerCalls, 1)
	metadata, ok := fc.createServerCalls[0].SpecMap["server"].(map[string]any)["metadata"].(map[string]any)
	require.True(t, ok, "the create carried no metadata at all")
	assert.Equal(t, "image-of-the-day", metadata[ImageMetadataKey])
}

// newConnectInfoGroup builds a group whose single instance is ACTIVE and
// addressable, ready for ConnectInfo to be called against it.
func newConnectInfoGroup(t *testing.T) *InstanceGroup {
	t.Helper()

	fc := newFakeClient()
	fc.server = &servers.Server{ID: "server-1", Status: "ACTIVE", AccessIPv4: "10.0.0.5"}

	g := newTestGroup(fc, nil)
	g.UseIgnition = true

	return g
}

// createInstance authorizes the plugin's SSH key for os_admin_user when no
// username is configured, but ConnectInfo used to report g.settings.Username
// verbatim — i.e. "" — so the connector dialed with an empty SSH user and
// authentication failed. fleeting's own acceptance suite guards this with
// require.NotEmpty(t, info.Username).
func TestConnectInfo_UsernameFallsBackToOSAdminUser(t *testing.T) {
	g := newConnectInfoGroup(t)
	g.settings = provider.Settings{} // connector_config.username deliberately unset
	g.imgProps.Store(&openstackclient.ImageProperties{OSAdminUser: "core"})

	info, err := g.ConnectInfo(t.Context(), "server-1")
	require.NoError(t, err)

	assert.Equal(t, "core", info.Username)
	assert.Equal(t, "10.0.0.5", info.ExternalAddr)
}

// An explicitly configured username must win over the image property.
func TestConnectInfo_ConfiguredUsernameWinsOverOSAdminUser(t *testing.T) {
	g := newConnectInfoGroup(t)
	g.settings = provider.Settings{
		ConnectorConfig: provider.ConnectorConfig{Username: "operator"},
	}
	g.imgProps.Store(&openstackclient.ImageProperties{OSAdminUser: "core"})

	info, err := g.ConnectInfo(t.Context(), "server-1")
	require.NoError(t, err)

	assert.Equal(t, "operator", info.Username)
}

// With neither source available, fail loudly rather than handing the
// connector an empty user that dies with an opaque SSH error.
func TestConnectInfo_ErrorsWhenNoUsernameAvailable(t *testing.T) {
	g := newConnectInfoGroup(t)
	g.settings = provider.Settings{}
	g.imgProps.Store(&openstackclient.ImageProperties{})

	_, err := g.ConnectInfo(t.Context(), "server-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "os_admin_user")
}

// The same fallback must drive the Ignition key injection, so the account
// the key is authorized for matches the one ConnectInfo reports.
func TestCreateInstance_IgnitionUsesOSAdminUserForKeyInjection(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)
	g.UseIgnition = true
	g.sshPubKey = "ssh-rsa AAAAB3NzaC1yc2E test"
	g.settings = provider.Settings{}
	g.imgProps.Store(&openstackclient.ImageProperties{OSAdminUser: "core"})

	_, err := g.createInstance(t.Context())
	require.NoError(t, err)

	require.Len(t, fc.createServerCalls, 1)

	// gophercloud base64-encodes user_data into the create payload, so
	// decode it back to the Ignition config before inspecting it.
	raw, err := json.Marshal(fc.createServerCalls[0].SpecMap)
	require.NoError(t, err)
	var parsed struct {
		Server struct {
			UserData string `json:"user_data"`
		} `json:"server"`
	}
	require.NoError(t, json.Unmarshal(raw, &parsed))
	require.NotEmpty(t, parsed.Server.UserData)

	ign, err := base64.StdEncoding.DecodeString(parsed.Server.UserData)
	require.NoError(t, err)

	var cfg struct {
		Passwd struct {
			Users []struct {
				Name              string   `json:"name"`
				SSHAuthorizedKeys []string `json:"sshAuthorizedKeys"`
			} `json:"users"`
		} `json:"passwd"`
	}
	require.NoError(t, json.Unmarshal(ign, &cfg))
	require.Len(t, cfg.Passwd.Users, 1)
	assert.Equal(t, "core", cfg.Passwd.Users[0].Name,
		"the key must be authorized for the same account ConnectInfo reports")
	assert.Equal(t, []string{g.sshPubKey}, cfg.Passwd.Users[0].SSHAuthorizedKeys)
}

// An instance on two subnets whose second port cannot be made has a first
// port already sitting in Neutron. No server exists yet — CreateServer has
// not been called — so nothing can be about to bind it, and it goes back
// immediately rather than waiting on the sweep.
func TestCreateInstance_CleansUpEarlierPortsWhenALaterOneFails(t *testing.T) {
	fc := newFakeClient()
	fc.createPortErrAfter = 2

	g := newTestGroup(fc, []PluginNetwork{
		{UUID: "network-a", SubnetID: "subnet-a"},
		{UUID: "network-b", SubnetID: "subnet-b"},
	})

	_, err := g.createInstance(t.Context())

	require.Error(t, err)
	require.Len(t, fc.createPortCalls, 2, "the second port must have been attempted")
	assert.Equal(t, []string{"port-1"}, fc.deletedPorts(), "the port that did get made must not be left behind")
	assert.Empty(t, fc.createServerCalls, "and no server may be asked for")
}

// A 4xx is Nova having read the request and declined it, so nothing was
// built and the ports it would have used are free to go straight back.
func TestCreateInstance_CleanupPortsWhenNovaRejectsTheCreate(t *testing.T) {
	fc := newFakeClient()
	fc.createServerErr = respondWithStatus(http.StatusForbidden)

	g := newTestGroup(fc, []PluginNetwork{
		{UUID: "n", SubnetID: "s"},
	})

	id, err := g.createInstance(t.Context())
	assert.Error(t, err)
	assert.Empty(t, id)
	require.Len(t, fc.createPortCalls, 1, "port should still have been pre-created")
	assert.Equal(t, []string{"port-1"}, fc.deletePortCalls, "a rejected create leaves nothing behind to protect")
}

// Nova answers POST /servers before the instance reaches a compute node, so
// a response lost on the way back leaves a server that exists and is about
// to be given these ports. Deleting them takes the network away from a
// machine that is booting.
func TestCreateInstance_AdoptsAServerWhoseCreateResponseWasLost(t *testing.T) {
	fc := newFakeClient()
	fc.createServerErr = errors.New("read tcp: connection reset by peer")
	fc.listServersFunc = func() []servers.Server {
		// Nova built it; only the acknowledgement went missing, so the
		// server is in the listing carrying the token this create wrote.
		return []servers.Server{{
			ID:     "server-built-anyway",
			Status: "BUILD",
			Metadata: map[string]string{
				MetadataKey:         "test-asg",
				InstanceMetadataKey: lastInstanceToken(t, fc),
			},
		}}
	}

	g := newTestGroup(fc, []PluginNetwork{{UUID: "n", SubnetID: "s"}})

	id, err := g.createInstance(t.Context())

	require.NoError(t, err, "a server that exists is a successful create, whatever the transport did")
	assert.Equal(t, "server-built-anyway", id)
	assert.Empty(t, fc.deletedPorts(), "the ports Nova is about to bind must survive")
}

// No server carries the token, but Nova lists a server it has only just
// accepted with a lag of its own, so this is not proof that nothing was
// built. The ports stay and the sweep decides later, on the same token.
func TestCreateInstance_KeepsPortsWhenTheCreateOutcomeIsUnknown(t *testing.T) {
	fc := newFakeClient()
	fc.createServerErr = context.DeadlineExceeded

	g := newTestGroup(fc, []PluginNetwork{{UUID: "n", SubnetID: "s"}})

	id, err := g.createInstance(t.Context())

	require.Error(t, err)
	assert.Empty(t, id)
	require.Len(t, fc.createPortCalls, 1)
	assert.Empty(t, fc.deletedPorts(), "an unattached port costs an address; a deleted one can cost an instance")
}

// The listing that would settle it failed too. Same answer: keep the ports.
func TestCreateInstance_KeepsPortsWhenNovaCannotBeAsked(t *testing.T) {
	fc := newFakeClient()
	fc.createServerErr = errors.New("connection reset")
	fc.listServersErr = errors.New("nova is unreachable")

	g := newTestGroup(fc, []PluginNetwork{{UUID: "n", SubnetID: "s"}})

	_, err := g.createInstance(t.Context())

	require.Error(t, err)
	assert.Empty(t, fc.deletedPorts())
}

func TestValidateNameTemplate(t *testing.T) {
	tests := []struct {
		name     string
		template string
		wantErr  bool
	}{
		{"decimal verb", "vm-%d", false},
		{"zero padded verb", "runner-%03d", false},
		{"verb in the middle", "ci-%d-worker", false},
		{"no verb", "runner", true},
		{"escaped percent only", "runner-100%%", true},
		{"string verb", "runner-%s", true},
		{"two verbs", "runner-%d-%d", true},
		{"unknown verb", "runner-%y", true},
		{"empty", "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateNameTemplate(tc.template)
			if tc.wantErr {
				require.Error(t, err)
				require.Contains(t, err.Error(), "server_spec.name")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// Without validation, a template lacking an integer verb reaches Nova with
// fmt's error marker baked into the server name. Pin that so the Init guard
// cannot regress unnoticed.
func TestCreateInstance_NameWithoutVerbLeaksFmtMarker(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)
	g.ServerSpec.Name = "runner"

	require.Error(t, validateNameTemplate(g.ServerSpec.Name))

	_, err := g.createInstance(t.Context())
	require.NoError(t, err)

	require.Len(t, fc.createServerCalls, 1)
	require.Equal(t, "runner%!(EXTRA int=1)", serverNameFromCall(t, fc.createServerCalls[0]))
}

// A valid template is expanded to a distinct name per instance.
func TestCreateInstance_NameTemplateExpandsPerInstance(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)
	g.ServerSpec.Name = "runner-%d"

	require.NoError(t, validateNameTemplate(g.ServerSpec.Name))

	for range 2 {
		_, err := g.createInstance(t.Context())
		require.NoError(t, err)
	}

	require.Len(t, fc.createServerCalls, 2)
	require.Equal(t, "runner-1", serverNameFromCall(t, fc.createServerCalls[0]))
	require.Equal(t, "runner-2", serverNameFromCall(t, fc.createServerCalls[1]))
}

func TestHeartbeat_ActiveInstanceIsHealthy(t *testing.T) {
	fc := newFakeClient()
	fc.server = &servers.Server{ID: "server-1", Status: "ACTIVE"}
	g := newTestGroup(fc, nil)

	require.NoError(t, g.Heartbeat(t.Context(), "server-1"))
}

func TestHeartbeat_NonActiveInstanceIsUnhealthy(t *testing.T) {
	fc := newFakeClient()
	fc.server = &servers.Server{ID: "server-1", Status: "SHUTOFF"}
	g := newTestGroup(fc, nil)

	err := g.Heartbeat(t.Context(), "server-1")
	require.Error(t, err)
	require.ErrorIs(t, err, provider.ErrInstanceUnhealthy)
	require.Contains(t, err.Error(), "SHUTOFF")
}

func TestHeartbeat_GetServerErrorPropagates(t *testing.T) {
	fc := newFakeClient()
	fc.getServerErr = errors.New("boom")
	g := newTestGroup(fc, nil)

	err := g.Heartbeat(t.Context(), "server-1")
	require.Error(t, err)
	require.ErrorIs(t, err, fc.getServerErr)
}

// Suspend/Resume must satisfy provider.InstanceGroup, but Init never
// advertises provider.CapabilitySuspendResume, so the runner's provisioner
// never actually calls them. Pin that they report "not supported" rather
// than silently pretending to succeed.
func TestSuspendResume_ReportNotSupported(t *testing.T) {
	g := newTestGroup(newFakeClient(), nil)

	succeeded, err := g.Suspend(t.Context(), []string{"server-1"})
	require.Nil(t, succeeded)
	require.ErrorIs(t, err, provider.ErrSuspendResumeNotSupported)

	succeeded, err = g.Resume(t.Context(), []string{"server-1"})
	require.Nil(t, succeeded)
	require.ErrorIs(t, err, provider.ErrSuspendResumeNotSupported)
}

// respondWithStatus builds the gophercloud error DeletePort returns for a
// given HTTP status, matching what gophercloud.ResponseCodeIs checks for.
func respondWithStatus(status int) error {
	return gophercloud.ErrUnexpectedResponseCode{Actual: status}
}

// DELETE /servers/{id} answers before Nova finishes detaching the server's
// ports in the background, so an immediate DeletePort on a pre-created port
// can race that teardown and see a 409 while the port is still owned by the
// still-deleting server. This test simulates exactly one such conflict and
// asserts deletePortRetryingConflict retries rather than giving up — it
// takes ~1s of real wall-clock time because gophercloud.WaitFor polls on a
// fixed 1-second ticker.
func TestDeletePortRetryingConflict_RetriesOnConflictThenSucceeds(t *testing.T) {
	fc := newFakeClient()
	attempts := 0
	fc.deletePortFunc = func(string) error {
		attempts++
		if attempts == 1 {
			return respondWithStatus(http.StatusConflict)
		}
		return nil
	}
	g := newTestGroup(fc, nil)

	err := g.deletePortRetryingConflict(t.Context(), "port-1")
	require.NoError(t, err)
	assert.Equal(t, 2, attempts)
}

// A 404 means the port is already gone — Nova's own teardown or a previous
// attempt beat us to it — and must be treated as success, not an error.
func TestDeletePortRetryingConflict_NotFoundIsSuccess(t *testing.T) {
	fc := newFakeClient()
	fc.deletePortFunc = func(string) error {
		return respondWithStatus(http.StatusNotFound)
	}
	g := newTestGroup(fc, nil)

	require.NoError(t, g.deletePortRetryingConflict(t.Context(), "port-1"))
	assert.Len(t, fc.deletePortCalls, 1, "404 must not be retried")
}

// A port that is never released (e.g. the server delete itself failed
// server-side) must not retry forever — deletePortRetryingConflict gives up
// once its context deadline passes and returns that error to the caller.
func TestDeletePortRetryingConflict_GivesUpWhenContextExpires(t *testing.T) {
	fc := newFakeClient()
	fc.deletePortFunc = func(string) error {
		return respondWithStatus(http.StatusConflict)
	}
	g := newTestGroup(fc, nil)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	err := g.deletePortRetryingConflict(ctx, "port-1")
	require.Error(t, err)
	assert.GreaterOrEqual(t, len(fc.deletePortCalls), 1)
}

// Errors other than 409/404 (e.g. auth failures, 500s) are real failures,
// not the teardown race, and must not be retried.
func TestDeletePortRetryingConflict_OtherErrorsAreNotRetried(t *testing.T) {
	fc := newFakeClient()
	wantErr := errors.New("boom")
	fc.deletePortFunc = func(string) error {
		return wantErr
	}
	g := newTestGroup(fc, nil)

	err := g.deletePortRetryingConflict(t.Context(), "port-1")
	require.ErrorIs(t, err, wantErr)
	assert.Len(t, fc.deletePortCalls, 1)
}

// End-to-end through Decrease: a port that loses the teardown race once
// still gets cleaned up, and the instance is still reported as
// successfully deleted (port cleanup failures never fail the deletion —
// the server really is gone either way).
func TestDecrease_PortCleanupRetriesConflictThenSucceeds(t *testing.T) {
	fc := newFakeClient()
	attempts := 0
	fc.deletePortFunc = func(string) error {
		attempts++
		if attempts == 1 {
			return respondWithStatus(http.StatusConflict)
		}
		return nil
	}
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})

	id, err := g.createInstance(t.Context())
	require.NoError(t, err)

	succeeded, err := g.Decrease(t.Context(), []string{id})
	require.NoError(t, err)
	assert.Equal(t, []string{id}, succeeded)
	assert.Equal(t, 2, attempts)
}

// updateCall records one (id, state) pair reported through Update's
// callback.
type updateCall struct {
	ID    string
	State provider.State
}

func collectUpdates(g *InstanceGroup, t *testing.T) ([]updateCall, error) {
	t.Helper()
	var calls []updateCall
	err := g.Update(t.Context(), func(id string, state provider.State) {
		calls = append(calls, updateCall{id, state})
	})
	return calls, err
}

// A Nova instance that reaches ERROR will never become usable again, and
// GitLab Runner's provisioner only calls Decrease for instances an operator
// explicitly requested removal of — it never acts on its own initiative
// just because Update reports a bad state. Without deleting it itself, the
// plugin would leak the instance forever. This is the fix for reporting it
// as StateTimeout, which had the exact same leak (see deleteInstance).
func TestUpdate_ErrorInstanceIsSelfDeleted(t *testing.T) {
	fc := newFakeClient()
	fc.listServersResult = []servers.Server{
		{ID: "server-1", Status: "ERROR", Metadata: map[string]string{MetadataKey: "test-asg"}},
	}
	g := newTestGroup(fc, nil)

	calls, err := collectUpdates(g, t)
	require.NoError(t, err)

	require.Equal(t, []string{"server-1"}, fc.deleteServerCalls, "ERROR instance must be deleted by the plugin itself")
	require.Equal(t, []updateCall{{"server-1", provider.StateDeleting}}, calls)
}

// SHUTOFF and UNKNOWN instances are equally abandoned by Nova and equally
// invisible to the runner's own removal logic, so they must be self-deleted
// too, not just relabeled.
func TestUpdate_ShutoffAndUnknownInstancesAreSelfDeleted(t *testing.T) {
	for _, status := range []string{"SHUTOFF", "UNKNOWN"} {
		t.Run(status, func(t *testing.T) {
			fc := newFakeClient()
			fc.listServersResult = []servers.Server{
				{ID: "server-1", Status: status, Metadata: map[string]string{MetadataKey: "test-asg"}},
			}
			g := newTestGroup(fc, nil)

			calls, err := collectUpdates(g, t)
			require.NoError(t, err)

			require.Equal(t, []string{"server-1"}, fc.deleteServerCalls)
			require.Equal(t, []updateCall{{"server-1", provider.StateDeleting}}, calls)
		})
	}
}

// A pre-created port on a broken instance must be cleaned up the same way
// Decrease would clean it up, including the async-teardown retry.
func TestUpdate_ErrorInstanceCleansUpItsPorts(t *testing.T) {
	fc := newFakeClient()
	fc.portsByDevice = map[string][]ports.Port{
		"server-1": {{ID: "port-1", Description: PortDescription}},
	}
	fc.listServersResult = []servers.Server{
		{ID: "server-1", Status: "ERROR", Metadata: map[string]string{MetadataKey: "test-asg"}},
	}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	require.Equal(t, []string{"port-1"}, fc.deletePortCalls)
}

// A DeleteServer failure must NOT fail the update. fleeting's provisioner
// treats a non-nil Update as "this snapshot is untrustworthy" and skips
// provision() for the whole cycle; since the plugin reports these instances
// as StateDeleting and removal() skips StateDeleting instances, an instance
// Nova refuses to delete (a locked server, a policy denial) would otherwise
// stop the group from ever scaling up again. Report StateDeleting so the
// instance stays tracked and the next cycle retries the delete.
func TestUpdate_ErrorInstanceDeleteFailureDoesNotFailTheUpdate(t *testing.T) {
	fc := newFakeClient()
	fc.deleteServerFunc = func(string) error { return errors.New("nova unavailable") }
	fc.listServersResult = []servers.Server{
		{ID: "server-1", Status: "ERROR", Metadata: map[string]string{MetadataKey: "test-asg"}},
	}
	g := newTestGroup(fc, nil)

	calls, err := collectUpdates(g, t)
	require.NoError(t, err, "a per-instance delete failure must not fail the whole update cycle")
	require.Equal(t, []updateCall{{"server-1", provider.StateDeleting}}, calls)

	// Second cycle: the instance is still listed, so the delete is retried.
	calls, err = collectUpdates(g, t)
	require.NoError(t, err)
	require.Equal(t, []updateCall{{"server-1", provider.StateDeleting}}, calls)
	require.Equal(t, []string{"server-1", "server-1"}, fc.deletedServers(), "the failed delete must be retried next cycle")
}

// A healthy instance in the same batch must still be reported normally when
// a sibling's delete fails — the failure is contained to its own instance.
func TestUpdate_DeleteFailureDoesNotSuppressHealthyInstances(t *testing.T) {
	fc := newFakeClient()
	fc.deleteServerFunc = func(string) error { return errors.New("nova unavailable") }
	fc.listServersResult = []servers.Server{
		{ID: "broken", Status: "ERROR", Metadata: map[string]string{MetadataKey: "test-asg"}},
		{ID: "healthy", Status: "ACTIVE", Created: time.Now().Add(-time.Hour), Metadata: map[string]string{MetadataKey: "test-asg"}},
	}
	g := newTestGroup(fc, nil)

	calls, err := collectUpdates(g, t)
	require.NoError(t, err)
	require.Equal(t, []updateCall{
		{"broken", provider.StateDeleting},
		{"healthy", provider.StateRunning},
	}, calls)
}

// Console output isn't always available the moment a server reports ACTIVE.
// That must leave the instance reported as still creating, not drop it from
// the update entirely: an unreported instance accumulates missed updates and
// the provisioner prunes it as timed out after five of them, while the real
// server keeps running and billing.
func TestUpdate_ConsoleOutputFailureStillReportsInstance(t *testing.T) {
	fc := newFakeClient()
	fc.consoleOutputErr = errors.New("console not available yet")
	fc.listServersResult = []servers.Server{
		{ID: "server-1", Status: "ACTIVE", Created: time.Now(), Metadata: map[string]string{MetadataKey: "test-asg"}},
	}
	g := newTestGroup(fc, nil)
	g.BootTime = time.Hour // force the console-output path

	calls, err := collectUpdates(g, t)
	require.NoError(t, err, "an unreadable console log means 'not ready yet', not a failed cycle")
	require.Equal(t, []updateCall{{"server-1", provider.StateCreating}}, calls)
}

// Failing to enumerate the group at all IS fatal to the cycle: the snapshot
// really is untrustworthy, and acting on it could double-provision.
func TestUpdate_ListServersFailureIsReturned(t *testing.T) {
	fc := newFakeClient()
	wantErr := errors.New("nova unreachable")
	fc.listServersErr = wantErr
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.ErrorIs(t, err, wantErr)
}

// runners.autoscaler.connector_config lets an operator set protocol/os/arch
// explicitly. ConnectInfo must treat those as an override, not a default
// that image-property detection is free to clobber — matching the
// precedence resolveUsername already applies to Username.
func TestConnectInfo_OperatorProtocolOverridesImageDetection(t *testing.T) {
	g := newConnectInfoGroup(t)
	g.settings.Protocol = provider.ProtocolWinRM
	g.imgProps.Store(&openstackclient.ImageProperties{OSType: "linux", OSAdminUser: "core"})

	info, err := g.ConnectInfo(t.Context(), "server-1")
	require.NoError(t, err)
	assert.Equal(t, provider.ProtocolWinRM, info.Protocol, "operator-configured protocol must not be overwritten by linux image detection")
}

func TestConnectInfo_OperatorOSAndArchOverrideImageDetection(t *testing.T) {
	g := newConnectInfoGroup(t)
	g.settings.OS = "freebsd"
	g.settings.Arch = "arm64"
	g.imgProps.Store(&openstackclient.ImageProperties{OSType: "linux", Architecture: "x86_64", OSAdminUser: "core"})

	info, err := g.ConnectInfo(t.Context(), "server-1")
	require.NoError(t, err)
	assert.Equal(t, "freebsd", info.OS)
	assert.Equal(t, "arm64", info.Arch)
}

// Without an operator override, image properties still drive OS/Arch/
// Protocol detection exactly as before.
func TestConnectInfo_ImageDetectionFillsUnsetFields(t *testing.T) {
	g := newConnectInfoGroup(t)
	g.imgProps.Store(&openstackclient.ImageProperties{OSType: "windows", Architecture: "aarch64", OSAdminUser: "Administrator"})

	info, err := g.ConnectInfo(t.Context(), "server-1")
	require.NoError(t, err)
	assert.Equal(t, provider.ProtocolWinRM, info.Protocol)
	assert.Equal(t, "windows", info.OS)
	assert.Equal(t, "arm64", info.Arch)
}

// No image properties at all (e.g. image_name/image_ref_from_metadata
// unset) still defaults to linux/amd64/ssh.
func TestConnectInfo_NoImagePropertiesDefaultsToLinuxAmd64SSH(t *testing.T) {
	g := newConnectInfoGroup(t)
	g.settings.Username = "core"

	info, err := g.ConnectInfo(t.Context(), "server-1")
	require.NoError(t, err)
	assert.Equal(t, provider.ProtocolSSH, info.Protocol)
	assert.Equal(t, "linux", info.OS)
	assert.Equal(t, "amd64", info.Arch)
}

// copier.Copy is shallow for maps and slices, so every field createInstance
// mutates has to be cloned first. Metadata is the subtle one: without the
// clone, tagging the instance with MetadataKey writes straight through into
// g.ServerSpec.Metadata, leaving the operator's configured spec permanently
// modified — and mutated concurrently if Increase ever runs in parallel.
func TestCreateInstance_DoesNotMutateSourceSpecMetadata(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)
	g.ServerSpec.Metadata = map[string]string{"owner": "platform"}

	_, err := g.createInstance(t.Context())
	require.NoError(t, err)

	assert.Equal(t, map[string]string{"owner": "platform"}, g.ServerSpec.Metadata,
		"the group's configured metadata must not gain the per-instance cluster tag")

	// The tag must still reach Nova on the instance itself.
	require.Len(t, fc.createServerCalls, 1)
	sent, ok := serverFieldFromCall(t, fc.createServerCalls[0], "metadata").(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "platform", sent["owner"])
	assert.Equal(t, "test-asg", sent[MetadataKey])
	assert.NotEmpty(t, sent[InstanceMetadataKey], "the instance needs its creation token")
}

// Same aliasing hazard for the boot-volume block device, and for Metadata
// again. Sequentially the block-device append is invisible (it writes past
// the source slice's length), so the failure mode only shows up when two
// creates overlap: both write the same shared backing array and the same
// shared map. Run under -race, this is what proves the clones are load
// bearing rather than decorative.
func TestCreateInstance_ConcurrentCreatesDoNotShareSpecState(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)
	g.ServerSpec.ImageRef = "image-uuid"
	g.ServerSpec.Metadata = map[string]string{"owner": "platform"}
	// A data volume the operator configured, in a slice with spare
	// capacity — so an un-cloned append writes in place instead of
	// reallocating.
	g.ServerSpec.BlockDevice = append(make([]servers.BlockDevice, 0, 4), servers.BlockDevice{
		BootIndex:       -1,
		SourceType:      servers.SourceBlank,
		DestinationType: servers.DestinationVolume,
		VolumeSize:      10,
	})
	g.VolumeType = "ssd"
	g.VolumeSize = 40

	const concurrency = 8

	var wg sync.WaitGroup
	for range concurrency {
		wg.Add(1)

		go func() {
			defer wg.Done()

			_, err := g.createInstance(t.Context())
			assert.NoError(t, err)
		}()
	}

	wg.Wait()

	assert.Equal(t, map[string]string{"owner": "platform"}, g.ServerSpec.Metadata,
		"the group's configured metadata must not gain the per-instance cluster tag")
	assert.Len(t, g.ServerSpec.BlockDevice, 1,
		"the group's configured block devices must not accumulate boot volumes")

	require.Len(t, fc.createServerCalls, concurrency)
	for i, call := range fc.createServerCalls {
		bdm, ok := serverFieldFromCall(t, call, "block_device_mapping_v2").([]any)
		require.True(t, ok, "call %d has no block device mapping", i)
		assert.Len(t, bdm, 2, "call %d must carry the operator's data volume plus exactly one boot volume", i)
	}
}

// Decrease deletes concurrently so a batch can't stall the provisioner's
// single reconcile goroutine for portCleanupTimeout per instance. The
// succeeded list must still come back in the caller's order.
func TestDecrease_DeletesConcurrentlyAndPreservesOrder(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)

	ids := []string{"server-c", "server-a", "server-b"}

	succeeded, err := g.Decrease(t.Context(), ids)
	require.NoError(t, err)
	assert.Equal(t, ids, succeeded, "succeeded must mirror the caller's order, not completion order")
	assert.Equal(t, []string{"server-a", "server-b", "server-c"}, fc.deletedServers())
}

// A batch where one instance fails must still report the rest as deleted,
// and must attribute the error rather than dropping it.
func TestDecrease_PartialFailureReportsTheRest(t *testing.T) {
	fc := newFakeClient()
	wantErr := errors.New("nova unavailable")
	fc.deleteServerFunc = func(serverID string) error {
		if serverID == "server-b" {
			return wantErr
		}

		return nil
	}
	g := newTestGroup(fc, nil)

	succeeded, err := g.Decrease(t.Context(), []string{"server-a", "server-b", "server-c"})
	require.ErrorIs(t, err, wantErr)
	assert.Equal(t, []string{"server-a", "server-c"}, succeeded)
}

// portCleanupTimeout is a budget for the whole cleanup, not per port: an
// instance's ports are released by the same background teardown at roughly
// the same moment, so charging each port its own timeout would multiply the
// worst-case stall for no benefit. Ports are therefore deleted concurrently
// and share one deadline.
func TestCleanupPorts_DeletesConcurrentlyUnderOneDeadline(t *testing.T) {
	fc := newFakeClient()
	released := make(chan struct{})
	fc.deletePortFunc = func(string) error {
		// Every port stays conflicted until the teardown "completes",
		// which only happens once all of them are in flight — so this
		// can only finish if the deletes overlap.
		<-released

		return nil
	}
	g := newTestGroup(fc, nil)

	done := make(chan struct{})
	go func() {
		defer close(done)
		g.cleanupPorts(t.Context(), []string{"port-1", "port-2", "port-3"})
	}()

	require.Eventually(t, func() bool { return len(fc.deletedPorts()) == 3 }, 5*time.Second, 10*time.Millisecond,
		"all three DeletePort calls must be in flight at once")
	close(released)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanupPorts did not return")
	}

	assert.Equal(t, []string{"port-1", "port-2", "port-3"}, fc.deletedPorts())
}

// The connector dials InternalAddr unless use_external_addr is set, so the
// fixed address has to land there and the floating one on ExternalAddr —
// otherwise a runner sharing the tenant network is routed out through NAT.
func TestConnectInfo_ReportsFixedAsInternalAndFloatingAsExternal(t *testing.T) {
	fc := newFakeClient()
	fc.server = &servers.Server{
		ID:     "server-1",
		Status: "ACTIVE",
		Addresses: map[string]any{
			"tenant": []any{
				map[string]any{"addr": "10.0.0.5", "version": float64(4), "OS-EXT-IPS:type": "fixed"},
				map[string]any{"addr": "203.0.113.9", "version": float64(4), "OS-EXT-IPS:type": "floating"},
			},
		},
	}

	g := newTestGroup(fc, nil)
	g.settings.Username = "core"

	info, err := g.ConnectInfo(t.Context(), "server-1")
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.5", info.InternalAddr)
	assert.Equal(t, "203.0.113.9", info.ExternalAddr)
}

// An explicitly configured accessIPv4 is the operator naming the address to
// use, so it wins for both endpoints.
func TestConnectInfo_AccessIPv4OverridesAddressSelection(t *testing.T) {
	fc := newFakeClient()
	fc.server = &servers.Server{
		ID:         "server-1",
		Status:     "ACTIVE",
		AccessIPv4: "192.0.2.7",
		Addresses: map[string]any{
			"tenant": []any{
				map[string]any{"addr": "10.0.0.5", "version": float64(4), "OS-EXT-IPS:type": "fixed"},
			},
		},
	}

	g := newTestGroup(fc, nil)
	g.settings.Username = "core"

	info, err := g.ConnectInfo(t.Context(), "server-1")
	require.NoError(t, err)
	assert.Equal(t, "192.0.2.7", info.InternalAddr)
	assert.Equal(t, "192.0.2.7", info.ExternalAddr)
}

// A server Nova no longer knows about is unhealthy, not an API failure —
// the runner has to stop scheduling onto it rather than retrying a lookup.
func TestHeartbeat_MissingServerIsUnhealthy(t *testing.T) {
	fc := newFakeClient()
	fc.getServerErr = gophercloud.ErrUnexpectedResponseCode{Actual: http.StatusNotFound}
	g := newTestGroup(fc, nil)

	err := g.Heartbeat(t.Context(), "server-1")
	require.ErrorIs(t, err, provider.ErrInstanceUnhealthy)
	assert.Contains(t, err.Error(), "no longer exists")
}

// serverFieldFromCall reads one field out of the server object in a captured
// CreateServer payload. ToServerCreateMap returns a heterogeneous
// map[string]any whose nested values keep their concrete Go types, so this
// round-trips through JSON for uniformly-typed values to assert on — the
// same reason extractPortRefs does.
// serverTokenFromCall pulls the creation token out of the metadata the
// plugin sent to Nova.
func serverTokenFromCall(t *testing.T, call createServerCall) string {
	t.Helper()

	metadata, ok := serverFieldFromCall(t, call, "metadata").(map[string]any)
	require.True(t, ok, "create payload has no metadata map")

	token, ok := metadata[InstanceMetadataKey].(string)
	require.True(t, ok, "create payload carries no instance token")

	return token
}

func serverFieldFromCall(t *testing.T, call createServerCall, field string) any {
	t.Helper()

	raw, err := json.Marshal(call.SpecMap)
	require.NoError(t, err)

	var parsed struct {
		Server map[string]any `json:"server"`
	}
	require.NoError(t, json.Unmarshal(raw, &parsed))

	return parsed.Server[field]
}

// Statuses an instance cannot recover from on its own must be self-deleted,
// the same as ERROR/SHUTOFF. SUSPENDED, SHELVED and SHELVED_OFFLOADED need
// an explicit resume/unshelve the plugin never issues (Init doesn't
// advertise CapabilitySuspendResume) and SOFT_DELETED is awaiting reclaim,
// so without this they sat in StateCreating forever, holding a slot in the
// group while nothing pruned them.
// PAUSED, RESCUE and VERIFY_RESIZE belong here with the rest: each needs
// an explicit unpause, unrescue or confirm-resize that neither the plugin
// nor the runner will ever issue. Reported as transient they are
// StateCreating forever — fleeting only prunes an instance that stops
// being reported — so each one holds a slot against max_instances until a
// human notices.
func TestUpdate_UnrecoverableStatusesAreSelfDeleted(t *testing.T) {
	for _, status := range []string{
		"SOFT_DELETED", "SUSPENDED", "SHELVED", "SHELVED_OFFLOADED",
		"PAUSED", "RESCUE", "VERIFY_RESIZE",
	} {
		t.Run(status, func(t *testing.T) {
			fc := newFakeClient()
			fc.listServersResult = []servers.Server{
				{ID: "server-1", Status: status, Metadata: map[string]string{MetadataKey: "test-asg"}},
			}
			g := newTestGroup(fc, nil)

			calls, err := collectUpdates(g, t)
			require.NoError(t, err)
			assert.Equal(t, []string{"server-1"}, fc.deletedServers())
			assert.Equal(t, []updateCall{{"server-1", provider.StateDeleting}}, calls)
		})
	}
}

// A transient status means Nova is working on the instance and it is
// expected back in ACTIVE. Report it as still creating so the runner stops
// scheduling onto it, but do NOT destroy a machine that is coming back.
func TestUpdate_TransientStatusesAreNotDeleted(t *testing.T) {
	for _, status := range []string{
		"BUILD", "MIGRATING", "REBUILD",
		"REBOOT", "HARD_REBOOT", "RESIZE", "REVERT_RESIZE", "PASSWORD",
	} {
		t.Run(status, func(t *testing.T) {
			fc := newFakeClient()
			fc.listServersResult = []servers.Server{
				{ID: "server-1", Status: status, Metadata: map[string]string{MetadataKey: "test-asg"}},
			}
			g := newTestGroup(fc, nil)

			calls, err := collectUpdates(g, t)
			require.NoError(t, err)
			assert.Empty(t, fc.deletedServers(), "a recoverable instance must not be destroyed")
			assert.Equal(t, []updateCall{{"server-1", provider.StateCreating}}, calls)
		})
	}
}

// A status this plugin has never seen is reported as still creating rather
// than deleted — destroying a machine we don't understand is the worse
// failure — but it must not pass silently.
func TestUpdate_UnrecognizedStatusIsReportedNotDeleted(t *testing.T) {
	fc := newFakeClient()
	fc.listServersResult = []servers.Server{
		{ID: "server-1", Status: "SOME_FUTURE_STATUS", Metadata: map[string]string{MetadataKey: "test-asg"}},
	}
	g := newTestGroup(fc, nil)

	calls, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Empty(t, fc.deletedServers())
	assert.Equal(t, []updateCall{{"server-1", provider.StateCreating}}, calls)
}

// --- orphan-port sweep -----------------------------------------------------
//
// deleteInstance can only reclaim ports Nova has already attached, because it
// finds them by device_id. Ports that never got attached — a build that died
// before it was scheduled, a server an operator deleted by hand, a prune that
// skipped Decrease — are invisible to it and leak an address from the
// subnet's allocation pool forever. The sweep reconciles against the tags the
// plugin stamps on its own ports instead, which are independent of the
// binding and which nothing else in a project writes.

// testPortDescription and testPortTags are what newTestGroup's group writes
// onto the ports it pre-creates. The tags decide ownership; the description
// is only there for a human reading the port list.
const testPortDescription = PortDescription + ":test-asg"

var testPortTags = []string{PortDescription, MetadataKey + ":test-asg"}

// orphanPort builds a pre-created port as Neutron would report it: provably
// ours by tags, unattached, carrying a creation token no server list contains
// and a creation stamp of age ago.
//
// Deliberately no Neutron CreatedAt — the sweep must work on a cloud without
// the standard-attr-timestamp extension, which is every cloud as far as these
// tests are concerned.
func orphanPort(id string, age time.Duration) ports.Port {
	return ports.Port{
		ID:          id,
		Name:        "runner-" + id,
		Description: testPortDescription,
		Tags: append(slices.Clone(testPortTags),
			InstanceMetadataKey+":token-"+id,
			CreatedTagKey+":"+strconv.FormatInt(time.Now().Add(-age).Unix(), 10)),
	}
}

// liveServer is the server that owns port, as ListServers would report it:
// same creation token, so the sweep can see the two belong together.
func liveServer(id, status string, port ports.Port) servers.Server {
	return servers.Server{
		ID:      id,
		Name:    port.Name,
		Status:  status,
		Created: time.Now().Add(-time.Hour),
		Metadata: map[string]string{
			MetadataKey:         "test-asg",
			InstanceMetadataKey: instanceToken(port),
		},
	}
}

func TestSweepOrphanPorts_DeletesUnattachedPortsPastGrace(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsResult = []ports.Port{orphanPort("port-leaked", orphanPortGrace+time.Minute)}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Equal(t, []string{"port-leaked"}, fc.deletedPorts(), "an unattached port older than the grace period is a leak")
}

// An Init that never returns is a runner that never schedules a job, and
// the context Init is handed need not carry a deadline of its own.
func TestInitPortTagging_BoundsTheProbesItMakes(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})

	require.NoError(t, g.initPortTagging(t.Context()))
	require.True(t, fc.supportsPortTagsHadDeadline, "startup must not ask Neutron a question it cannot stop waiting on")

	// Measured after the call, so the deadline is already partly spent.
	assert.LessOrEqual(t, time.Until(fc.supportsPortTagsDeadline), initProbeBudget)
}

// The plugin writes this key on every instance to tie it to the ports
// pre-created for it, so a configured value would be dropped on the floor.
// Silently losing metadata is the kind of thing that is only noticed much
// later, in cloud-init.
// The name is the whole of the ownership boundary: two configurations that
// share it discover each other's instances and delete each other's ports,
// each behaving exactly as designed. Omitting it is how that happens by
// accident.
func TestValidateGroupName(t *testing.T) {
	tests := []struct {
		name    string
		group   string
		wantErr string
	}{
		{"a plain name is fine", "ci-workers", ""},
		{"an inner space is fine", "ci workers", ""},
		{"empty is not", "", "name is required"},
		{"nor is a leading space", " ci", "whitespace"},
		{"nor a trailing one", "ci ", "whitespace"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateGroupName(tc.group)

			if tc.wantErr == "" {
				assert.NoError(t, err)

				return
			}

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// Which credentials the plugin came up on is not visible in the
// configuration: a cloud name wins over the OS_* variables, and OS_CLOUD
// supplies a cloud name whether or not the config mentions one.
func TestLogCredentialSource(t *testing.T) {
	tests := []struct {
		name       string
		authConfig openstackclient.EnvCloudConfig
		want       string
	}{
		{
			"a cloud name is clouds.yaml",
			openstackclient.EnvCloudConfig{CloudConfig: openstackclient.CloudConfig{Cloud: "sys11"}},
			"clouds.yaml",
		},
		{
			"no cloud name is the environment",
			openstackclient.EnvCloudConfig{},
			"OS_* environment variables",
		},
		{
			"auth_from_env beats a cloud name, and says so",
			openstackclient.EnvCloudConfig{CloudConfig: openstackclient.CloudConfig{Cloud: "sys11"}, FromEnv: true},
			"the cloud name is ignored",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sink := newLogSink()
			sink.logger = hclog.New(&hclog.LoggerOptions{Output: sink.buf, Level: hclog.Info})

			g := newTestGroup(newFakeClient(), nil)
			g.log = sink.logger

			g.logCredentialSource(&tc.authConfig)

			assert.Contains(t, sink.String(), tc.want)
		})
	}
}

// The plugin overwrites this key on every create, so a configured value
// would silently never reach Nova — and here it would also cost ConnectInfo
// the one thing that tells it which image an instance booted from.
func TestValidateReservedMetadata_RejectsTheImageKey(t *testing.T) {
	g := newTestGroup(newFakeClient(), nil)
	g.ServerSpec.Metadata = map[string]string{ImageMetadataKey: "mine"}

	err := g.validateReservedMetadata()

	require.Error(t, err)
	assert.Contains(t, err.Error(), ImageMetadataKey)
}

// volume_size and volume_type describe one boot volume between them, and
// createInstance appends the block device only when it has both. Supplying
// one alone used to pass Init and then do nothing at all: the instance
// booted from ephemeral disk, which is invisible until something goes
// looking at where the root disk actually lives.
func TestValidateBootVolume_RejectsHalfAConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name       string
		size       int
		volumeType string
		want       string
	}{
		{"a size with no type", 40, "", "volume_size is set to 40"},
		{"a type with no size", 0, "ssd", `volume_type is set to "ssd"`},
		{"a negative size", -40, "ssd", "cannot be negative"},
		{"a negative size with no type", -40, "", "cannot be negative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newTestGroup(newFakeClient(), nil)
			g.VolumeSize = tc.size
			g.VolumeType = tc.volumeType

			err := g.validateBootVolume()

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// Both together is the configuration that works, and neither is the
// default — every group that boots from ephemeral disk.
func TestValidateBootVolume_AcceptsBothOrNeither(t *testing.T) {
	g := newTestGroup(newFakeClient(), nil)
	require.NoError(t, g.validateBootVolume())

	g.VolumeSize, g.VolumeType = 40, "ssd"
	require.NoError(t, g.validateBootVolume())
}

// A boot volume the plugin would add and a boot_index 0 device the operator
// already wrote are two answers to the same question.
func TestValidateBootVolume_StillRejectsACompetingBootDevice(t *testing.T) {
	g := newTestGroup(newFakeClient(), nil)
	g.VolumeSize, g.VolumeType = 40, "ssd"
	g.ServerSpec.BlockDevice = []servers.BlockDevice{{BootIndex: 0}}

	err := g.validateBootVolume()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "block_device_mapping_v2")
}

// boot_time is the window an instance gets to finish provisioning itself.
// time.ParseDuration takes a negative one, and Update then finds the
// deadline already past for every server the moment it appears — so ACTIVE
// is reported Running with cloud-init never asked whether it finished.
func TestParseBootTime(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      string
		want    time.Duration
		wantErr string
	}{
		{name: "unset is no wait to enforce", in: "", want: 0},
		{name: "a duration is taken as written", in: "10m", want: 10 * time.Minute},
		{name: "nonsense is refused", in: "soon", wantErr: "failed to parse boot_time"},
		{name: "a negative duration is refused", in: "-10m", wantErr: "cannot be negative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseBootTime(tc.in)

			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestValidateReservedMetadata_RejectsTheInstanceTokenKey(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)
	g.ServerSpec.Metadata = map[string]string{InstanceMetadataKey: "mine"}

	err := g.validateReservedMetadata()

	require.Error(t, err)
	assert.Contains(t, err.Error(), InstanceMetadataKey)
}

// The group key has always been overwritten, and getInstances filters on
// it, so anyone setting it is already running with the plugin's value.
// Refusing to start would turn a setting that never worked into an outage
// on upgrade, so this one is only said out loud.
func TestValidateReservedMetadata_OnlyWarnsAboutTheGroupKey(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)
	g.ServerSpec.Metadata = map[string]string{MetadataKey: "someone-elses-value"}

	assert.NoError(t, g.validateReservedMetadata())
}

// A project shared with something else that writes these tags is outside what
// the sweep can be sure of, so an operator can turn the deleting off and keep
// everything else.
func TestSweepOrphanPorts_CanBeTurnedOff(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsResult = []ports.Port{orphanPort("port-leaked", orphanPortGrace+time.Minute)}
	g := newTestGroup(fc, nil)
	g.DisableOrphanPortSweep = true

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Empty(t, fc.deletedPorts(), "disable_orphan_port_sweep must stop the plugin deleting anything")
	assert.Empty(t, fc.listPortsByTagsCalls, "and stop it listing, since it can act on nothing it finds")
}

// The sweep's listing must carry a deadline of its own. Update runs on the
// context fleeting builds with context.Background, and the OpenStack HTTP
// client sets no timeout, so a Neutron that accepts the connection and then
// says nothing would otherwise hold the goroutine that drives reconcile,
// provision and Decrease for as long as the socket stayed open.
func TestSweepOrphanPorts_TheListingIsBounded(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsResult = []ports.Port{orphanPort("port-leaked", orphanPortGrace+time.Minute)}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)

	require.Equal(t, 1, fc.listPortsByTagsCalls)
	require.True(t, fc.listPortsByTagsHadDeadline, "the listing must not inherit the provisioner's undelimited context")

	// Measured after the call, so the deadline is already partly spent: it
	// can only be under the budget, never at it.
	assert.LessOrEqual(t, time.Until(fc.listPortsByTagsDeadline), orphanPortLookupBudget)
}

// A listing that runs out of time is a skipped cleanup cycle, not a failed
// Update: the provisioner treats a non-nil Update as an untrustworthy
// snapshot and stops provisioning for the cycle, which is far worse than
// leaving a leaked port for another five minutes.
func TestSweepOrphanPorts_AnExpiredListingSkipsTheCycle(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsResult = []ports.Port{orphanPort("port-leaked", orphanPortGrace+time.Minute)}
	fc.listPortsByTagsErr = context.DeadlineExceeded
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)

	require.NoError(t, err)
	assert.Empty(t, fc.deletedPorts(), "nothing was listed, so nothing may be deleted")
}

// stalePort is a port Neutron still records as bound to serverID, long past
// the grace period, made for an instance no server list contains: what
// cleanupPorts leaves behind when Neutron never finishes the release and
// Decrease reports success anyway.
func stalePort(id, serverID string) ports.Port {
	p := orphanPort(id, orphanPortGrace+time.Minute)
	p.DeviceID = serverID

	return p
}

// A device_id outlives a teardown Neutron did not finish, so skipping every
// port that has one would hide such a port from all later sweeps — the
// permanent leak the sweep exists to prevent.
func TestSweepOrphanPorts_ReclaimsAPortBoundToAServerNovaHasForgotten(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsResult = []ports.Port{stalePort("port-stale", "server-gone")}
	fc.getServerFunc = func(string) (*servers.Server, error) {
		return nil, respondWithStatus(http.StatusNotFound)
	}

	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Equal(t, []string{"port-stale"}, fc.deletedPorts())
}

// The group's own server list cannot settle this on its own: getInstances
// filters by the group metadata key, so a server whose metadata was edited —
// or one missing from a momentarily inconsistent listing — is absent from it
// while its VM runs. Nova gets asked, and a server that answers keeps its
// port.
func TestSweepOrphanPorts_LeavesAPortWhoseServerNovaStillHas(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsResult = []ports.Port{stalePort("port-bound", "server-unlisted")}
	fc.getServerFunc = func(serverID string) (*servers.Server, error) {
		return &servers.Server{ID: serverID}, nil
	}

	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Empty(t, fc.deletedPorts(), "a port whose server exists is deleteInstance's, not the sweep's")
}

// Only a 404 authorises the delete. A question Nova could not answer is not
// an answer, and the next sweep asks again.
func TestSweepOrphanPorts_LeavesAPortWhenNovaCannotBeAsked(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsResult = []ports.Port{stalePort("port-unknown", "server-unknown")}
	fc.getServerFunc = func(string) (*servers.Server, error) {
		return nil, errors.New("nova is unreachable")
	}

	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Empty(t, fc.deletedPorts())
}

// A port bound to a server the group still has is deleteInstance's, and the
// sweep must not even ask about it — that is the common case, and one Nova
// call per port per sweep would be pure waste.
func TestSweepOrphanPorts_DoesNotQuestionAPortBoundToALiveServer(t *testing.T) {
	fc := newFakeClient()

	port := stalePort("port-attached", "server-1")
	fc.listPortsByTagsResult = []ports.Port{port}

	// Deliberately a different creation token, so the binding is the only
	// thing keeping this port: an instance that outlived the port's own
	// bookkeeping still owns its port.
	srv := liveServer("server-1", "ACTIVE", port)
	srv.Metadata[InstanceMetadataKey] = "token-someone-else"
	fc.listServersResult = []servers.Server{srv}
	fc.getServerFunc = func(string) (*servers.Server, error) {
		t.Error("the sweep asked Nova about a server it had just listed")

		return nil, nil
	}

	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Empty(t, fc.deletedPorts())
}

// The sweep can arrive with every leaked port in the project at once, so
// what reaches Neutron has to stay bounded however long the batch is — and
// every port in it still has to be attempted.
func TestDeletePorts_StaysWithinTheConcurrencyCap(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)

	portIDs := make([]string, 200)
	for idx := range portIDs {
		portIDs[idx] = fmt.Sprintf("port-%03d", idx)
	}

	var (
		inFlight atomic.Int64
		peak     atomic.Int64
		attempts atomic.Int64
	)

	g.deletePorts(t.Context(), portIDs, func(context.Context, string) error {
		defer inFlight.Add(-1)

		attempts.Add(1)

		now := inFlight.Add(1)
		for {
			high := peak.Load()
			if now <= high || peak.CompareAndSwap(high, now) {
				break
			}
		}

		// Long enough that the workers genuinely overlap; without it the
		// pool could run the whole batch one port at a time and the cap
		// would never be tested.
		time.Sleep(time.Millisecond)

		return nil
	})

	assert.Equal(t, int64(len(portIDs)), attempts.Load(), "every port gets its attempt")
	assert.LessOrEqual(t, peak.Load(), int64(maxConcurrentDeletes), "and no more than the cap are ever in flight")
	assert.Zero(t, inFlight.Load(), "deletePorts must not return while work is still running")
}

// A cleanup that runs out of time has to stop, not hang. Whatever is left
// goes unattempted, which is what both callers want: the sweep lists again
// in five minutes, and a teardown past its budget has nothing better to do.
func TestDeletePorts_StopsWhenTheContextIsDone(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	portIDs := make([]string, 200)
	for idx := range portIDs {
		portIDs[idx] = fmt.Sprintf("port-%03d", idx)
	}

	var attempts atomic.Int64

	g.deletePorts(ctx, portIDs, func(context.Context, string) error {
		attempts.Add(1)
		cancel()

		// Keeps every worker busy while the context is dead, so the loop
		// handing out work finds nobody waiting and takes the exit.
		time.Sleep(time.Millisecond)

		return nil
	})

	assert.Less(t, attempts.Load(), int64(len(portIDs)), "a cancelled cleanup must not work through the whole batch")
}

// Ports Neutron keeps refusing to delete must not consume the sweep's budget.
// Every worker slot would otherwise sit in the teardown retry loop until the
// deadline, and since Neutron lists in a stable order it would be these same
// ports every sweep — a few stuck ports permanently hiding every real leak
// behind them.
func TestSweepOrphanPorts_AStuckPortDoesNotStarveTheRest(t *testing.T) {
	fc := newFakeClient()

	// Comfortably more stuck ports than there are worker slots, so under a
	// retry loop the ports at the back could not be reached at all.
	const stuckPorts = 3 * maxConcurrentDeletes

	leaked := []ports.Port{orphanPort("port-behind-them", orphanPortGrace+time.Minute)}
	for idx := range stuckPorts {
		leaked = append(leaked, orphanPort(fmt.Sprintf("port-stuck-%02d", idx), orphanPortGrace+time.Minute))
	}

	fc.listPortsByTagsResult = leaked
	fc.deletePortFunc = func(portID string) error {
		if strings.HasPrefix(portID, "port-stuck-") {
			return respondWithStatus(http.StatusConflict)
		}

		return nil
	}

	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)

	attempted := slices.Clone(fc.deletePortCalls)
	slices.Sort(attempted)

	assert.Len(t, attempted, stuckPorts+1, "every port gets one attempt, and no port gets a second")
	assert.Len(t, slices.Compact(attempted), stuckPorts+1, "and each attempt is against a different port")
	assert.Contains(t, fc.deletedPorts(), "port-behind-them", "including the real leak sharing the batch with them")
}

// The port of an instance Nova is still building is unattached too — device_id
// is only written once the instance reaches a compute node. Deleting it would
// strip a live build of its only NIC, so the grace period must protect it.
func TestSweepOrphanPorts_KeepsPortsInsideGrace(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsResult = []ports.Port{orphanPort("port-building", time.Minute)}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Empty(t, fc.deletedPorts(), "a recently created port may belong to an instance that is still being built")
}

func TestSweepOrphanPorts_KeepsAttachedPorts(t *testing.T) {
	fc := newFakeClient()
	attached := orphanPort("port-in-use", 24*time.Hour)
	attached.DeviceID = "server-1"
	fc.listPortsByTagsResult = []ports.Port{attached}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Empty(t, fc.deletedPorts(), "an attached port belongs to a live instance; deleteInstance owns it")
}

// A port young enough that Nova may simply not have listed its server yet is
// protected by its own creation stamp — the one the plugin wrote onto it.
func TestSweepOrphanPorts_KeepsPortsInsideTheGraceByTheirOwnStamp(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsResult = []ports.Port{orphanPort("port-in-flight", time.Minute)}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Empty(t, fc.deletedPorts())
}

// The defect this stamp closes: the plugin restarts between CreatePort and
// Nova listing the server, so an in-process record would be empty and the
// cloud reports no created_at. The stamp is on the port, so a fresh process
// reads the same age the old one would have.
func TestSweepOrphanPorts_HonoursTheGraceAcrossARestart(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsResult = []ports.Port{orphanPort("port-in-flight", time.Minute)}

	// A group with nothing in memory at all is exactly what Init leaves
	// behind, and what a second plugin process mid-rollout would see.
	restarted := newTestGroup(fc, nil)

	_, err := collectUpdates(restarted, t)
	require.NoError(t, err)
	assert.Empty(t, fc.deletedPorts(),
		"a port whose stamp is inside the grace must survive a process that never created it")
}

// Once the stamp is past the grace and no server carries the token, the port
// is a leak — on a cloud with no created_at as much as on one with it.
func TestSweepOrphanPorts_ReclaimsPortsTheCloudCannotDate(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsResult = []ports.Port{orphanPort("port-abandoned", orphanPortGrace+time.Minute)}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Equal(t, []string{"port-abandoned"}, fc.deletedPorts())
}

// A stamp that cannot be read is no stamp at all, and a port of unknown age
// is never deleted.
func TestSweepOrphanPorts_KeepsPortsWithAnUnreadableStamp(t *testing.T) {
	for _, stamp := range []string{"", CreatedTagKey + ":not-a-number"} {
		t.Run(stamp, func(t *testing.T) {
			fc := newFakeClient()
			port := orphanPort("port-odd", orphanPortGrace+time.Hour)
			port.Tags = append(slices.Clone(testPortTags), InstanceMetadataKey+":token-odd")
			if stamp != "" {
				port.Tags = append(port.Tags, stamp)
			}
			fc.listPortsByTagsResult = []ports.Port{port}
			g := newTestGroup(fc, nil)

			_, err := collectUpdates(g, t)
			require.NoError(t, err)
			assert.Empty(t, fc.deletedPorts(), "a port of unknown age must never be swept")
		})
	}
}

// A host clock that has gone backwards makes a port look as if it were
// created in the future. That must fail towards keeping it.
func TestSweepOrphanPorts_KeepsPortsStampedInTheFuture(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsResult = []ports.Port{orphanPort("port-future", -time.Hour)}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Empty(t, fc.deletedPorts())
}

// The stamp goes on in the same PUT as the ownership tags, so no port the
// sweep can see is ever without one.
func TestCreateInstance_StampsPreCreatedPortsWithTheirCreationTime(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})

	before := time.Now().Add(-time.Second)
	_, err := g.createInstance(t.Context())
	require.NoError(t, err)

	require.Len(t, fc.createPortCalls, 1)
	stamped, ok := portCreatedAt(ports.Port{Tags: fc.createPortCalls[0].Tags})
	require.True(t, ok, "every pre-created port needs a readable creation stamp")
	assert.WithinRange(t, stamped, before, time.Now().Add(time.Second))
}

// A build can sit unscheduled for far longer than the grace period —
// waiting on capacity, on a volume, on Neutron — and its port stays
// unattached the whole time, because device_id is written on the compute
// node. Age is therefore not an ownership signal: as long as Nova still
// lists the instance the port was made for, the port is live.
func TestSweepOrphanPorts_KeepsPortsOfAServerStillInTheGroup(t *testing.T) {
	fc := newFakeClient()
	stalled := orphanPort("port-slow-build", 24*time.Hour)
	fc.listPortsByTagsResult = []ports.Port{stalled}
	fc.listServersResult = []servers.Server{liveServer("server-1", "BUILD", stalled)}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Empty(t, fc.deletedPorts(), "a port whose instance Nova still lists may yet be bound")
}

// The mirror image: the same aged, unattached port with no server of its
// name left is the leak the sweep exists for.
func TestSweepOrphanPorts_DeletesPortsWhoseServerIsGone(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsResult = []ports.Port{orphanPort("port-leaked", 24*time.Hour)}
	fc.listServersResult = []servers.Server{{
		ID:       "server-1",
		Name:     "runner-something-else",
		Status:   "ACTIVE",
		Created:  time.Now().Add(-time.Hour),
		Metadata: map[string]string{MetadataKey: "test-asg"},
	}}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Equal(t, []string{"port-leaked"}, fc.deletedPorts())
}

// A port tagged as this group's but carrying no creation token cannot be
// attributed to any instance, so it is left alone however old it is.
func TestSweepOrphanPorts_KeepsPortsWithNoCreationToken(t *testing.T) {
	fc := newFakeClient()
	untokened := orphanPort("port-legacy", 24*time.Hour)
	untokened.Tags = slices.Clone(testPortTags)
	fc.listPortsByTagsResult = []ports.Port{untokened}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Empty(t, fc.deletedPorts(), "a port with no token cannot be tied to an instance")
}

// The defect a creation token exists to close: the instance counter restarts
// with the process, so a fresh vm-1 after a restart carries the same *name*
// as the leaked port of an earlier vm-1. Matching on the name would shield
// that leak for as long as the new server lived.
func TestSweepOrphanPorts_ReclaimsALeakWhoseServerNameCameRoundAgain(t *testing.T) {
	fc := newFakeClient()
	leaked := orphanPort("port-from-a-past-life", 24*time.Hour)
	reborn := orphanPort("port-current", time.Minute)
	reborn.Name = leaked.Name

	fc.listPortsByTagsResult = []ports.Port{leaked, reborn}
	fc.listServersResult = []servers.Server{liveServer("server-1", "ACTIVE", reborn)}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Equal(t, []string{"port-from-a-past-life"}, fc.deletedPorts(),
		"the reused name must not shield the older leak, and must still protect the live port")
}

// Tags cannot be set in Neutron's create call, so at the instant the port
// exists the name is the only field carrying anything unique — and that is
// what lets a create whose response was lost be found again. It has to be
// the instance's own token, not just its name: names come from a counter
// that restarts with the process.
func TestCreateInstance_NamesPreCreatedPortsAfterTheirInstanceAndItsToken(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})

	_, err := g.createInstance(t.Context())
	require.NoError(t, err)

	require.Len(t, fc.createPortCalls, 1)
	require.Len(t, fc.createServerCalls, 1)

	token := serverTokenFromCall(t, fc.createServerCalls[0])
	assert.Equal(t, "vm-1-"+token, fc.createPortCalls[0].Name)
}

// A name Neutron would reject is a create that fails for no reason the
// operator can act on, so the readable half gives way and the token — the
// half that has to match exactly — is kept whole.
func TestPortName_KeepsTheTokenWhenTheNameWillNotFit(t *testing.T) {
	token := strings.Repeat("a", 32)
	name := portName(strings.Repeat("x", maxPortNameLength), token)

	assert.Len(t, name, maxPortNameLength)
	assert.True(t, strings.HasSuffix(name, "-"+token), "the token must survive intact: %s", name)
}

// A cloud can advertise the tag extension and still refuse this account the
// tag write, and only an attempt tells them apart. Left alone, every
// scale-up would create a port, fail to tag it, delete it and report a
// failed create — forever.
func TestCreateInstance_ContinuesWithoutTagsWhenTaggingIsForbidden(t *testing.T) {
	fc := newFakeClient()
	fc.refuseTags = true

	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})
	sink := newLogSink()
	g.log = sink.logger

	id, err := g.createInstance(t.Context())

	require.NoError(t, err, "a denied tag write must not cost the instance")
	assert.NotEmpty(t, id)
	require.Len(t, fc.createPortCalls, 2, "one attempt with tags, one without")
	assert.NotEmpty(t, fc.createPortCalls[0].Tags)
	assert.Empty(t, fc.createPortCalls[1].Tags)
	assert.Contains(t, sink.String(), "not tag them", "an operator has to be told, it is a permission they can grant")

	// The next create does not pay for the discovery again.
	_, err = g.createInstance(t.Context())
	require.NoError(t, err)
	require.Len(t, fc.createPortCalls, 3)
	assert.Empty(t, fc.createPortCalls[2].Tags)
}

// Switching tagging off retires the orphan sweep, which is the only thing
// that could ever have collected the port this attempt left untagged. So
// when the compensating delete failed too, the create fails rather than
// downgrading — otherwise the plugin buries one port and puts a second one
// up beside it for the same instance.
func TestCreateInstance_DoesNotDowngradeWhileAnUntaggedPortIsStillThere(t *testing.T) {
	fc := newFakeClient()
	fc.refuseTagsCleanupFails = true

	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})
	sink := newLogSink()
	g.log = sink.logger

	_, err := g.createInstance(t.Context())

	require.Error(t, err)
	assert.ErrorIs(t, err, openstackclient.ErrUntaggedPortLeft)
	require.Len(t, fc.createPortCalls, 1, "a second port would join the one nothing can reclaim")
	assert.True(t, g.portTagging.Load(), "the sweep is what would still have collected that port")
	assert.NotContains(t, sink.String(), "Continuing without tags")

	// Once an attempt does clean up after itself, the downgrade goes ahead.
	fc.refuseTagsCleanupFails = false
	fc.refuseTags = true

	_, err = g.createInstance(t.Context())

	require.NoError(t, err)
	assert.False(t, g.portTagging.Load())
}

// Tags off means ownership is no longer provable, so the sweep has to stop
// with it — the same degraded mode as a cloud with no tag extension.
func TestCreateInstance_ForbiddenTaggingAlsoStopsTheSweep(t *testing.T) {
	fc := newFakeClient()
	fc.refuseTags = true
	fc.listPortsByTagsResult = []ports.Port{orphanPort("port-leaked", orphanPortGrace+time.Minute)}

	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})

	_, err := g.createInstance(t.Context())
	require.NoError(t, err)
	require.False(t, g.portTagging.Load())

	_, err = collectUpdates(g, t)
	require.NoError(t, err)
	assert.Zero(t, fc.listPortsByTagsCalls, "nothing it found could be proved to be ours")
	assert.Empty(t, fc.deletedPorts())
}

// Ownership has to be provable before the sweep will delete anything, and
// tags are the proof: a namespace nothing else in a project writes, which
// Nova leaves alone when it binds the port.
func TestCreateInstance_TagsPreCreatedPortsWithProofOfOwnership(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})

	_, err := g.createInstance(t.Context())
	require.NoError(t, err)

	require.Len(t, fc.createPortCalls, 1)
	tags := fc.createPortCalls[0].Tags
	require.Len(t, tags, 4)
	assert.Equal(t, []string{PortDescription, MetadataKey + ":test-asg"}, tags[:2],
		"the fleet tag identifies the plugin, the second tag the group")
	assert.Equal(t, InstanceMetadataKey+":"+serverTokenFromCall(t, fc.createServerCalls[0]), tags[2],
		"the third tag has to match the token the server carries, or the two cannot be linked")
}

// On a cloud that cannot tag ports the plugin has no proof of ownership, so
// the sweep must not run at all — every unattached port there is one it
// cannot distinguish from someone else's.
func TestSweepOrphanPorts_DoesNotRunWithoutPortTagSupport(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsResult = []ports.Port{orphanPort("port-leaked", 24*time.Hour)}
	g := newTestGroup(fc, nil)
	g.portTagging.Store(false)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Zero(t, fc.listPortsByTagsCalls, "without proof of ownership there is nothing safe to sweep")
	assert.Empty(t, fc.deletedPorts())
}

// Port pre-creation worked on such a cloud before tagging existed and has to
// keep working: what it loses is the sweep, not the ability to scale.
func TestInitPortTagging_DegradesWhenTheCloudCannotTagPorts(t *testing.T) {
	fc := newFakeClient()
	fc.portTagsUnsupported = true
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})
	sink := newLogSink()
	g.log = sink.logger

	require.NoError(t, g.initPortTagging(t.Context()))
	assert.False(t, g.portTagging.Load())
	assert.Contains(t, sink.String(), "standard-attr-tag", "an operator has to be told the sweep is off")

	_, err := g.createInstance(t.Context())
	require.NoError(t, err)
	assert.Empty(t, fc.createPortCalls[0].Tags)
}

// Ports from before tagging cannot be reclaimed, so the one useful thing the
// plugin can do is say how many there are — once, at startup, where someone
// is looking.
func TestInitPortTagging_ReportsPortsOlderVersionsLeftBehind(t *testing.T) {
	fc := newFakeClient()
	attached := ports.Port{ID: "port-in-use", Description: PortDescription, DeviceID: "server-9"}
	fc.listPortsByDescriptionResult = []ports.Port{
		{ID: "port-legacy-1", Description: PortDescription},
		{ID: "port-legacy-2", Description: PortDescription},
		attached,
		orphanPort("port-current", time.Minute),
	}
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})
	sink := newLogSink()
	g.log = sink.logger

	require.NoError(t, g.initPortTagging(t.Context()))

	logged := sink.String()
	assert.Contains(t, logged, "count=2",
		"only the untagged, unattached ports need a manual cleanup")
	assert.NotContains(t, logged, "port-in-use")
}

// A create whose POST /ports response was lost leaves a port the plugin never
// learned the ID of: untagged, but carrying this group's description. It
// cannot be reclaimed either, and it is counted alongside the older ones.
func TestInitPortTagging_ReportsPortsStrandedByALostCreateResponse(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByDescriptionResult = []ports.Port{
		{ID: "port-stranded", Name: "vm-4", Description: PortDescription + ":test-asg"},
	}
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})
	sink := newLogSink()
	g.log = sink.logger

	require.NoError(t, g.initPortTagging(t.Context()))
	assert.Contains(t, sink.String(), "count=1")
}

func TestInitPortTagging_SaysNothingWhenThereIsNoLegacyToClean(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})
	sink := newLogSink()
	g.log = sink.logger

	require.NoError(t, g.initPortTagging(t.Context()))
	assert.False(t, sink.warned())
}

// A tag over Neutron's limit would 400 on every create, so it fails at Init
// where the operator can still read the reason.
func TestInitPortTagging_RejectsAGroupNameTooLongToTag(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})
	g.Name = strings.Repeat("g", maxPortTagLength)

	err := g.initPortTagging(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "shorten the instance group name")
}

// A comma in a tag cannot be escaped in Neutron's ?tags= filter, so a group
// named for one would tag its ports and then never find them again. That
// leaks silently, which is worse than refusing to start.
func TestInitPortTagging_RejectsAGroupNameTheTagsFilterCannotMatch(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})
	g.Name = "ci,west"

	err := g.initPortTagging(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rename the instance group")
}

// Dropping subnet_id from a configuration that had it does not remove the
// ports it already made. They are still tagged, so they are still provably
// this group's — and with nothing left to ever attach them, they are
// exactly what the sweep is for.
func TestInitPortTagging_SweepsWhatAnEarlierConfigurationLeftBehind(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid"}})
	g.portTagging.Store(false)

	require.NoError(t, g.initPortTagging(t.Context()))
	assert.True(t, g.portTagging.Load(), "ownership is provable, so the sweep has to run")
}

// A group that will create no ports cannot get its tags wrong, and this
// configuration starts fine today. All an unusable tag can cost here is the
// sweep.
func TestInitPortTagging_DoesNotFailOnAnUnusableTagWhenNothingWillBeCreated(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid"}})
	g.Name = "ci,west"
	g.portTagging.Store(false)

	require.NoError(t, g.initPortTagging(t.Context()))
	assert.False(t, g.portTagging.Load())
	assert.Zero(t, fc.listPortsByTagsCalls, "a tag that cannot be filtered for must not be filtered on")
}

// Nor does a cloud that will not answer the capability question.
func TestInitPortTagging_DoesNotFailOnAnUnaskableCloudWhenNothingWillBeCreated(t *testing.T) {
	fc := newFakeClient()
	fc.supportsPortTagsErr = errors.New("neutron unreachable")
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid"}})
	g.portTagging.Store(false)

	require.NoError(t, g.initPortTagging(t.Context()))
	assert.False(t, g.portTagging.Load())
}

// A group that does pre-create ports cannot start without knowing whether
// they will be provable, so there the same failure is fatal.
func TestInitPortTagging_FailsOnAnUnaskableCloudWhenPortsWillBeCreated(t *testing.T) {
	fc := newFakeClient()
	fc.supportsPortTagsErr = errors.New("neutron unreachable")
	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})

	require.Error(t, g.initPortTagging(t.Context()))
}

// Ports the plugin tagged are torn down with their instance whatever their
// description says — the tags are the proof, the description is a label.
func TestDeleteInstance_CleansUpTaggedPortsRegardlessOfDescription(t *testing.T) {
	fc := newFakeClient()
	tagged := orphanPort("port-tagged", time.Minute)
	tagged.Description = "renamed by an operator"
	fc.portsByDevice = map[string][]ports.Port{"server-1": {tagged}}
	fc.listServersResult = []servers.Server{
		{ID: "server-1", Status: "ERROR", Metadata: map[string]string{MetadataKey: "test-asg"}},
	}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Equal(t, []string{"port-tagged"}, fc.deletedPorts())
}

// The tags filter is applied by Neutron, but the sweep deletes things, so it
// re-checks rather than trusting a cloud to interpret the filter the way we
// expect. An untagged port cannot be proven to be the plugin's, and anything
// the plugin cannot prove it owns it must not delete — however much the rest
// of the port looks like one of its own.
func TestSweepOrphanPorts_IgnoresPortsItDidNotCreate(t *testing.T) {
	fc := newFakeClient()
	foreign := orphanPort("port-foreign", 24*time.Hour)
	foreign.Tags = nil
	fc.listPortsByTagsResult = []ports.Port{foreign, orphanPort("port-ours", 24*time.Hour)}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Equal(t, []string{"port-ours"}, fc.deletedPorts())
}

// The sweep is opportunistic cleanup. A Neutron failure must not fail the
// update cycle — fleeting's provisioner treats a non-nil Update as an
// untrustworthy snapshot and skips provisioning for the whole cycle.
func TestSweepOrphanPorts_ListFailureDoesNotFailTheUpdate(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByTagsErr = errors.New("neutron unreachable")
	fc.listServersResult = []servers.Server{
		{ID: "server-1", Status: "ACTIVE", Created: time.Now().Add(-time.Hour), Metadata: map[string]string{MetadataKey: "test-asg"}},
	}
	g := newTestGroup(fc, nil)

	calls, err := collectUpdates(g, t)
	require.NoError(t, err, "a failed port listing must not fail the update cycle")
	assert.Equal(t, []updateCall{{"server-1", provider.StateRunning}}, calls)
	assert.Empty(t, fc.deletedPorts(), "a failed listing must not be read as 'no ports exist'")
}

// Update runs every update_interval (15s in production) but orphans accrue
// over hours, so the sweep throttles itself instead of listing ports on every
// cycle.
func TestSweepOrphanPorts_IsThrottledAcrossUpdates(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)

	for range 3 {
		_, err := collectUpdates(g, t)
		require.NoError(t, err)
	}

	assert.Equal(t, 1, fc.listPortsByTagsCalls, "the sweep must not list ports on every update cycle")
}

// --- proactive token renewal ---

// Nova keeps the token that authenticated POST /servers and reuses it on the
// compute node to create the root volume, so a token that is merely valid
// *now* is not enough — it has to still be valid minutes later. Every create
// therefore states how much life it needs.
func TestCreateInstance_DemandsTokenValidityBeforeEveryCreate(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)
	g.TokenMinValidity = 10 * time.Minute

	for range 2 {
		_, err := g.createInstance(t.Context())
		require.NoError(t, err)
	}

	assert.Equal(t, []time.Duration{10 * time.Minute, 10 * time.Minute}, fc.tokenChecks())
}

// Renewing early is an optimisation, not a precondition. A Keystone blip
// while the token in hand is still valid must not stop a scale-up that would
// have succeeded before proactive renewal existed — otherwise every create
// gains a hard dependency on Keystone being reachable at that instant.
func TestCreateInstance_ProceedsWhenRenewalFailsButTokenIsStillValid(t *testing.T) {
	fc := newFakeClient()
	fc.ensureTokenValidForErr = fmt.Errorf("%w: keystone is rate limiting",
		openstackclient.ErrRenewalDeferred)

	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})
	g.TokenMinValidity = 10 * time.Minute

	id, err := g.createInstance(t.Context())

	require.NoError(t, err)
	assert.Equal(t, "server-1", id)
	assert.Len(t, fc.createServerCalls, 1, "a still-valid token must not block the create")
}

// A renewal failure over a token that has actually expired is different: the
// create would be doomed anyway, and failing before any port is pre-created
// leaves nothing to leak.
func TestCreateInstance_TokenRenewalFailureAbortsBeforeAllocating(t *testing.T) {
	fc := newFakeClient()
	fc.ensureTokenValidForErr = errors.New("keystone is down")

	g := newTestGroup(fc, []PluginNetwork{{UUID: "network-uuid", SubnetID: "subnet-uuid"}})
	g.TokenMinValidity = 10 * time.Minute

	id, err := g.createInstance(t.Context())

	require.Error(t, err)
	assert.Empty(t, id)
	assert.Empty(t, fc.createPortCalls, "no port may be created once the token could not be renewed")
	assert.Empty(t, fc.createServerCalls, "no server may be created once the token could not be renewed")
}

// A second instance group sharing the tenant writes its own name into the
// group tag, so neither sweep can reach the other's ports — even though both
// carry the shared fleet tag.
func TestSweepOrphanPorts_LeavesAnotherGroupsPortsAlone(t *testing.T) {
	fc := newFakeClient()
	theirs := orphanPort("port-other-group", 24*time.Hour)
	theirs.Description = PortDescription + ":other-asg"
	theirs.Tags = []string{PortDescription, MetadataKey + ":other-asg"}
	fc.listPortsByTagsResult = []ports.Port{theirs, orphanPort("port-ours", 24*time.Hour)}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Equal(t, []string{"port-ours"}, fc.deletedPorts())
}

// Ports created before the description carried a group name are still torn
// down with their instance — deleteInstance matches on the shared prefix,
// which is unambiguous there because the port is already attached to the
// server being deleted.
// The bare marker is shared by every group that ever ran this plugin in
// the project, and it is free-form text an operator could have typed onto a
// port of their own. Once no instance predates tagging there is nothing
// left for the fallback to rescue, so it can be switched off and tags
// become the only thing that deletes anything.
func TestDeleteInstance_LegacyPortCleanupCanBeTurnedOff(t *testing.T) {
	fc := newFakeClient()
	fc.portsByDevice = map[string][]ports.Port{
		"server-1": {
			{ID: "port-someone-elses", Description: PortDescription},
			{ID: "port-ours", Description: PortDescription, Tags: testPortTags},
		},
	}
	fc.listServersResult = []servers.Server{
		{ID: "server-1", Status: "ERROR", Metadata: map[string]string{MetadataKey: "test-asg"}},
	}

	g := newTestGroup(fc, nil)
	g.DisableLegacyPortCleanup = true

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Equal(t, []string{"port-ours"}, fc.deletedPorts(),
		"proof of ownership still deletes; a description on its own no longer does")
}

func TestDeleteInstance_CleansUpPortsFromBeforeGroupScopedDescriptions(t *testing.T) {
	fc := newFakeClient()
	fc.portsByDevice = map[string][]ports.Port{
		"server-1": {{ID: "port-legacy", Description: PortDescription}},
	}
	fc.listServersResult = []servers.Server{
		{ID: "server-1", Status: "ERROR", Metadata: map[string]string{MetadataKey: "test-asg"}},
	}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Equal(t, []string{"port-legacy"}, fc.deletedPorts())
}

// Port descriptions are operator-controlled, and an instance can carry ports
// the plugin never made. Teardown matches the two markers the plugin writes
// exactly, so a secondary port merely named after one survives its instance.
func TestDeleteInstance_LeavesPortsWhoseDescriptionOnlyStartsWithTheMarker(t *testing.T) {
	fc := newFakeClient()
	fc.portsByDevice = map[string][]ports.Port{
		"server-1": {
			{ID: "port-ours", Description: testPortDescription},
			{ID: "port-theirs", Description: PortDescription + "-backup"},
			{ID: "port-other-group", Description: PortDescription + ":other-asg"},
		},
	}
	fc.listServersResult = []servers.Server{
		{ID: "server-1", Status: "ERROR", Metadata: map[string]string{MetadataKey: "test-asg"}},
	}
	g := newTestGroup(fc, nil)

	_, err := collectUpdates(g, t)
	require.NoError(t, err)
	assert.Equal(t, []string{"port-ours"}, fc.deletedPorts())
}

// logSink captures whether anything was logged at Warn or above.
type logSink struct {
	logger hclog.Logger
	buf    *bytes.Buffer
}

func newLogSink() *logSink {
	buf := new(bytes.Buffer)

	return &logSink{
		logger: hclog.New(&hclog.LoggerOptions{Output: buf, Level: hclog.Warn}),
		buf:    buf,
	}
}

func (s *logSink) warned() bool { return s.buf.Len() > 0 }

func (s *logSink) String() string { return s.buf.String() }

func TestWarnIfTokenRenewalIneffective(t *testing.T) {
	tests := []struct {
		name          string
		minValidity   time.Duration
		cannotRenew   bool
		tokenLifetime time.Duration
		wantWarning   bool
	}{
		{"renewal disabled says nothing", 0, false, time.Hour, false},
		{"a workable threshold says nothing", 10 * time.Minute, false, time.Hour, false},
		{"the always default says nothing", openstackclient.AlwaysRenewToken, false, time.Hour, false},
		{"credentials that cannot re-authenticate warn", 10 * time.Minute, true, time.Hour, true},
		{"the always default still warns when renewal is impossible", openstackclient.AlwaysRenewToken, true, time.Hour, true},
		{"a threshold above the token lifetime warns", 2 * time.Hour, false, time.Hour, true},
		{"an unreadable token lifetime says nothing", 2 * time.Hour, false, 0, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeClient()
			fc.cannotRenewToken = tc.cannotRenew
			fc.tokenLifetime = tc.tokenLifetime

			sink := newLogSink()
			g := newTestGroup(fc, nil)
			g.log = sink.logger
			g.TokenMinValidity = tc.minValidity

			g.warnIfTokenRenewalIneffective()

			assert.Equal(t, tc.wantWarning, sink.warned())
		})
	}
}

func TestResolveTokenMinValidity(t *testing.T) {
	tests := []struct {
		name       string
		configured string
		want       time.Duration
		wantErr    bool
	}{
		{"unset renews before every create", "", openstackclient.AlwaysRenewToken, false},
		{"always is spelled out", TokenRenewAlways, openstackclient.AlwaysRenewToken, false},
		{"an explicit window is honoured", "20m", 20 * time.Minute, false},
		{"an explicit zero opts out", "0s", 0, false},
		{"an unparseable duration is rejected", "soon", 0, true},
		{"a negative window is rejected", "-5m", 0, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveTokenMinValidity(tc.configured)

			if tc.wantErr {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// A create whose response never arrived is reconciled against the group's
// server listing, and Nova does not always list a server the instant it
// accepts one. Reading the listing once and giving up leaves the runner
// paying for an instance nothing asked for: fleeting keeps the request
// outstanding after a failed create, so the server that turns up later is
// booked as unexpected and the next cycle creates another.
func TestCreateInstance_AdoptsAServerThatAppearsLate(t *testing.T) {
	fc := newFakeClient()
	fc.createServerErr = errors.New("timeout awaiting response headers")

	var listings atomic.Int32

	g := newTestGroup(fc, []PluginNetwork{{UUID: "net-1", SubnetID: "subnet-1"}})

	fc.listServersFunc = func() []servers.Server {
		// Empty until the third ask: Nova took the create, and the
		// listing has not caught up with it yet.
		if listings.Add(1) < 3 {
			return nil
		}

		return []servers.Server{{
			ID: "server-late",
			Metadata: map[string]string{
				MetadataKey:         g.Name,
				InstanceMetadataKey: lastInstanceToken(t, fc),
			},
		}}
	}

	id, err := g.createInstance(t.Context())

	require.NoError(t, err, "the server exists, so the create did not fail")
	assert.Equal(t, "server-late", id)
	assert.GreaterOrEqual(t, listings.Load(), int32(3), "it gave up before Nova caught up")
	assert.Empty(t, fc.deletedPorts(), "the adopted server's ports must stay attached to it")
}

// The budget is not open-ended: a server that never appears has to stop
// being waited for, and the ports it might have been given are left to the
// sweep rather than deleted on a guess.
func TestCreateInstance_StopsWaitingForAServerThatNeverAppears(t *testing.T) {
	fc := newFakeClient()
	fc.createServerErr = errors.New("timeout awaiting response headers")

	g := newTestGroup(fc, []PluginNetwork{{UUID: "net-1", SubnetID: "subnet-1"}})

	start := time.Now()
	id, err := g.createInstance(t.Context())

	require.Error(t, err)
	assert.Empty(t, id)
	assert.Less(t, time.Since(start), time.Second, "it waited past its budget")
	assert.Empty(t, fc.deletedPorts(), "an unanswered create must not take its ports with it")
}

// The poll is bounded by the caller's context too, so a runner shutting
// down does not have to wait out the budget.
func TestCreateInstance_StopsWaitingWhenTheCallerGivesUp(t *testing.T) {
	fc := newFakeClient()
	fc.createServerErr = errors.New("timeout awaiting response headers")

	g := newTestGroup(fc, []PluginNetwork{{UUID: "net-1", SubnetID: "subnet-1"}})
	g.createReconcileBudget = time.Minute
	g.createReconcileInterval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	start := time.Now()
	_, err := g.createInstance(ctx)

	require.Error(t, err)
	assert.Less(t, time.Since(start), time.Second, "it ignored the cancelled context")
}

// ConnectInfo has to work for instances that were already running when the
// process started, and with the username supplied through the image there
// is nothing else to fall back on. Only an explicit image_ref used to be
// resolved at startup, so a fleet configured by image name could not be
// reconnected to after a restart until some later create filled the cache.
func TestInitImageProperties_ResolvesAnImageNamedIndirectly(t *testing.T) {
	for _, spec := range []struct {
		name       string
		serverSpec ExtCreateOpts
	}{
		{"by name", ExtCreateOpts{ImageName: "worker-image"}},
		{"by metadata key", ExtCreateOpts{ImageRefFromMetadata: "image-uuid-key"}},
	} {
		t.Run(spec.name, func(t *testing.T) {
			fc := newFakeClient()
			fc.imageProps = &openstackclient.ImageProperties{OSAdminUser: "core"}

			g := newTestGroup(fc, nil)
			g.ServerSpec = spec.serverSpec

			require.NoError(t, g.initImageProperties(t.Context()))

			username, err := g.resolveUsername(g.imgProps.Load())
			require.NoError(t, err)
			assert.Equal(t, "core", username)
		})
	}
}

// But not at the cost of starting: the indirect forms are resolved again by
// every create, so a Glance that is briefly unavailable must not ground a
// fleet that would otherwise come up.
func TestInitImageProperties_AnIndirectLookupThatFailsIsNotFatal(t *testing.T) {
	fc := newFakeClient()
	fc.imageLookupErr = errors.New("glance is having a moment")

	g := newTestGroup(fc, nil)
	g.ServerSpec = ExtCreateOpts{ImageName: "worker-image"}

	assert.NoError(t, g.initImageProperties(t.Context()))
}

// An image_ref that cannot be read is a different thing: it names an image
// by ID, so failing to read it is a configuration error, and refusing to
// start over it is the check that has always been here.
func TestInitImageProperties_AnUnreadableImageRefStillFailsInit(t *testing.T) {
	fc := newFakeClient()
	fc.imagePropsErr = errors.New("no such image")

	g := newTestGroup(fc, nil)

	assert.Error(t, g.initImageProperties(t.Context()))
}

// createInstance and Init resolve the image through the same function, so
// the properties cached at startup are the ones a create would pick.
func TestResolveImage_PrefersANameOverAnExplicitRef(t *testing.T) {
	fc := newFakeClient()
	fc.imageRef = "resolved-image-uuid"

	g := newTestGroup(fc, nil)
	g.ServerSpec.ImageName = "worker-image"

	imageRef, err := g.resolveImage(t.Context())

	require.NoError(t, err)
	assert.Equal(t, "resolved-image-uuid", imageRef)
	assert.Equal(t, 1, fc.imageLookups)
}

func TestCreateInstance_SchedulerHintsAreForwarded(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)
	g.ServerSpec.SchedulerHints = &servers.SchedulerHintOpts{Group: "anti-affinity-group"}

	_, err := g.createInstance(t.Context())
	require.NoError(t, err)
	require.Len(t, fc.createServerCalls, 1)
	assert.Equal(t, g.ServerSpec.SchedulerHints, fc.createServerCalls[0].HintOpts)
}

func TestCreateInstance_IgnitionErrorsWhenNoUsernameAvailable(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)
	g.UseIgnition = true
	g.settings = provider.Settings{}
	g.imgProps.Store(&openstackclient.ImageProperties{})

	_, err := g.createInstance(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "os_admin_user")
	assert.Empty(t, fc.createServerCalls)
}

func TestCreateInstance_ResolvesImageByName(t *testing.T) {
	fc := newFakeClient()
	fc.imageRef = "resolved-image-uuid"
	fc.imageProps = &openstackclient.ImageProperties{OSAdminUser: "core"}

	g := newTestGroup(fc, nil)
	g.ServerSpec.ImageName = "flatcar-stable"

	_, err := g.createInstance(t.Context())
	require.NoError(t, err)

	assert.Equal(t, []string{"name:flatcar-stable"}, fc.imageLookupKeys)
	require.Len(t, fc.createServerCalls, 1)
	assert.Equal(t, "resolved-image-uuid", serverFieldFromCall(t, fc.createServerCalls[0], "imageRef"))
	assert.Equal(t, "core", g.imgProps.Load().OSAdminUser, "resolved image properties must be cached for ConnectInfo")
}

func TestCreateInstance_ImageByNameErrorPropagates(t *testing.T) {
	fc := newFakeClient()
	fc.imageLookupErr = errors.New("glance unavailable")

	g := newTestGroup(fc, nil)
	g.ServerSpec.ImageName = "flatcar-stable"

	_, err := g.createInstance(t.Context())
	require.ErrorIs(t, err, fc.imageLookupErr)
	assert.Empty(t, fc.createServerCalls, "CreateServer must not be called when image resolution fails")
}

func TestCreateInstance_ResolvesImageByMetadata(t *testing.T) {
	fc := newFakeClient()
	fc.imageRef = "metadata-image-uuid"
	fc.imageProps = &openstackclient.ImageProperties{OSAdminUser: "flatcar"}

	g := newTestGroup(fc, nil)
	g.ServerSpec.ImageRefFromMetadata = "image_id"

	_, err := g.createInstance(t.Context())
	require.NoError(t, err)

	assert.Equal(t, []string{"metadata:image_id"}, fc.imageLookupKeys)
	require.Len(t, fc.createServerCalls, 1)
	assert.Equal(t, "metadata-image-uuid", serverFieldFromCall(t, fc.createServerCalls[0], "imageRef"))
	assert.Equal(t, "flatcar", g.imgProps.Load().OSAdminUser)
}

func TestCreateInstance_ImageByMetadataErrorPropagates(t *testing.T) {
	fc := newFakeClient()
	fc.imageLookupErr = errors.New("metadata service unreachable")

	g := newTestGroup(fc, nil)
	g.ServerSpec.ImageRefFromMetadata = "image_id"

	_, err := g.createInstance(t.Context())
	require.ErrorIs(t, err, fc.imageLookupErr)
	assert.Empty(t, fc.createServerCalls)
}

func TestCreateInstance_ResolvesFlavorByName(t *testing.T) {
	fc := newFakeClient()
	fc.flavorRef = "resolved-flavor-uuid"

	g := newTestGroup(fc, nil)
	g.ServerSpec.FlavorName = "m1.small"

	_, err := g.createInstance(t.Context())
	require.NoError(t, err)

	assert.Equal(t, []string{"m1.small"}, fc.flavorNames)
	require.Len(t, fc.createServerCalls, 1)
	assert.Equal(t, "resolved-flavor-uuid", serverFieldFromCall(t, fc.createServerCalls[0], "flavorRef"))
}

func TestCreateInstance_FlavorByNameErrorPropagates(t *testing.T) {
	fc := newFakeClient()
	fc.flavorErr = errors.New("nova unavailable")

	g := newTestGroup(fc, nil)
	g.ServerSpec.FlavorName = "m1.small"

	_, err := g.createInstance(t.Context())
	require.ErrorIs(t, err, fc.flavorErr)
	assert.Empty(t, fc.createServerCalls)
}

func TestUpdate_CloudInitFinishedPromotesToRunning(t *testing.T) {
	fc := newFakeClient()
	fc.consoleOutput = "Cloud-init v. 21.4 finished at Mon, 01 Jan 2024 00:00:00 +0000"
	fc.listServersResult = []servers.Server{
		{ID: "server-1", Status: "ACTIVE", Created: time.Now(), Metadata: map[string]string{MetadataKey: "test-asg"}},
	}
	g := newTestGroup(fc, nil)
	g.BootTime = time.Hour // force the console-output path

	calls, err := collectUpdates(g, t)
	require.NoError(t, err)
	require.Equal(t, []updateCall{{"server-1", provider.StateRunning}}, calls)
}

func TestUpdate_IgnitionFinishedPromotesToRunning(t *testing.T) {
	fc := newFakeClient()
	fc.consoleOutput = "SSH host key: SHA256:abc rsa\nflatcar login: "
	fc.listServersResult = []servers.Server{
		{ID: "server-1", Status: "ACTIVE", Created: time.Now(), Metadata: map[string]string{MetadataKey: "test-asg"}},
	}
	g := newTestGroup(fc, nil)
	g.UseIgnition = true
	g.BootTime = time.Hour

	calls, err := collectUpdates(g, t)
	require.NoError(t, err)
	require.Equal(t, []updateCall{{"server-1", provider.StateRunning}}, calls)
}

func TestUpdate_BootNotFinishedYetStaysCreating(t *testing.T) {
	fc := newFakeClient()
	fc.consoleOutput = "still booting, nothing interesting here"
	fc.listServersResult = []servers.Server{
		{ID: "server-1", Status: "ACTIVE", Created: time.Now(), Metadata: map[string]string{MetadataKey: "test-asg"}},
	}
	g := newTestGroup(fc, nil)
	g.BootTime = time.Hour

	calls, err := collectUpdates(g, t)
	require.NoError(t, err)
	require.Equal(t, []updateCall{{"server-1", provider.StateCreating}}, calls)
}

// Decrease deletes concurrently so a batch can't stall the provisioner's
// single reconcile goroutine for portCleanupTimeout per instance. The
// succeeded list must still come back in the caller's order.
func TestIncrease_ReportsSucceededCountAndJoinsErrors(t *testing.T) {
	fc := newFakeClient()
	wantErr := errors.New("nova out of quota")
	var calls atomic.Int32
	fc.createServerFunc = func() error {
		if calls.Add(1) == 2 {
			return wantErr
		}
		return nil
	}
	g := newTestGroup(fc, nil)

	succeeded, err := g.Increase(t.Context(), 3)
	require.ErrorIs(t, err, wantErr)
	assert.Equal(t, 2, succeeded, "the two requests OpenStack accepted must still be counted")
}

func TestDecrease_EmptyInputReturnsNil(t *testing.T) {
	fc := newFakeClient()
	g := newTestGroup(fc, nil)

	succeeded, err := g.Decrease(t.Context(), nil)
	require.NoError(t, err)
	assert.Nil(t, succeeded)
	assert.Empty(t, fc.deleteServerCalls)
}

// One port Neutron refuses to delete must not keep an instance's other ports
// from being removed: the server is already gone, so nothing else will.
func TestCleanupPorts_OneRefusedDeleteDoesNotStopTheOthers(t *testing.T) {
	fc := newFakeClient()
	fc.deletePortFunc = func(portID string) error {
		if portID == "port-1" {
			return errors.New("neutron rejected the delete")
		}
		return nil
	}
	g := newTestGroup(fc, nil)

	g.cleanupPorts(t.Context(), []string{"port-1", "port-2", "port-3"})

	assert.Equal(t, []string{"port-1", "port-2", "port-3"}, fc.deletedPorts(),
		"every port must be attempted exactly once")
}

// ListPortsByDeviceID failing is non-fatal to deleteInstance: the server
// still gets deleted, just without a port list to clean up afterwards — a
// leaked port is preferable to refusing to delete a broken instance.
func TestDeleteInstance_ListPortsErrorStillDeletesServer(t *testing.T) {
	fc := newFakeClient()
	fc.listPortsByDeviceIDErr = errors.New("neutron unreachable")
	g := newTestGroup(fc, nil)

	err := g.deleteInstance(t.Context(), "server-1")
	require.NoError(t, err)
	assert.Equal(t, []string{"server-1"}, fc.deletedServers())
	assert.Empty(t, fc.deletePortCalls, "no port list means nothing to clean up")
}

func TestGetInstances_FiltersOutOtherClusters(t *testing.T) {
	fc := newFakeClient()
	fc.listServersResult = []servers.Server{
		{ID: "mine-1", Metadata: map[string]string{MetadataKey: "test-asg"}},
		{ID: "other-cluster", Metadata: map[string]string{MetadataKey: "other-asg"}},
		{ID: "no-metadata"},
	}
	g := newTestGroup(fc, nil)

	instances, err := g.getInstances(t.Context())
	require.NoError(t, err)
	require.Len(t, instances, 1)
	assert.Equal(t, "mine-1", instances[0].ID)
}

func TestConnectInfo_GetServerErrorPropagates(t *testing.T) {
	fc := newFakeClient()
	fc.getServerErr = errors.New("nova unreachable")
	g := newTestGroup(fc, nil)

	_, err := g.ConnectInfo(t.Context(), "server-1")
	require.ErrorIs(t, err, fc.getServerErr)
}

func TestConnectInfo_ErrorsWhenInstanceNotActive(t *testing.T) {
	fc := newFakeClient()
	fc.server = &servers.Server{ID: "server-1", Status: "BUILD"}
	g := newTestGroup(fc, nil)

	_, err := g.ConnectInfo(t.Context(), "server-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "BUILD")
}

func TestConnectInfo_MalformedAddressesErrors(t *testing.T) {
	fc := newFakeClient()
	fc.server = &servers.Server{
		ID:     "server-1",
		Status: "ACTIVE",
		// Addresses must be a list per network; a bare string is the kind of
		// malformed response extractAddresses has to reject instead of
		// panicking on.
		Addresses: map[string]any{"tenant": "not-a-list"},
	}
	g := newTestGroup(fc, nil)
	g.settings.Username = "core"

	_, err := g.ConnectInfo(t.Context(), "server-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected addresses")
}

func TestConnectInfo_UnknownOSTypeStillFillsField(t *testing.T) {
	fc := newFakeClient()
	fc.server = &servers.Server{ID: "server-1", Status: "ACTIVE", AccessIPv4: "10.0.0.5"}
	g := newTestGroup(fc, nil)
	g.settings.Username = "core"
	g.imgProps.Store(&openstackclient.ImageProperties{OSType: "plan9"})

	info, err := g.ConnectInfo(t.Context(), "server-1")
	require.NoError(t, err)
	assert.Equal(t, "plan9", info.OS, "an unrecognized os_type must still be reported, just without protocol/arch inference")
}

func TestConnectInfo_UnknownArchLeavesArchUnset(t *testing.T) {
	fc := newFakeClient()
	fc.server = &servers.Server{ID: "server-1", Status: "ACTIVE", AccessIPv4: "10.0.0.5"}
	g := newTestGroup(fc, nil)
	g.settings.Username = "core"
	g.imgProps.Store(&openstackclient.ImageProperties{Architecture: "sparc64"})

	info, err := g.ConnectInfo(t.Context(), "server-1")
	require.NoError(t, err)
	assert.Empty(t, info.Arch, "an unrecognized architecture must not be guessed at")
}
