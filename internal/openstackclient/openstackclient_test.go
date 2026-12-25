package openstackclient

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/gophercloud/gophercloud/v2/openstack/identity/v3/tokens"
	"github.com/gophercloud/gophercloud/v2/testhelper"
	thclient "github.com/gophercloud/gophercloud/v2/testhelper/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetImageProperties(t *testing.T) {
	assert := assert.New(t)

	img, err := os.ReadFile("../../testdata/image_get.json")
	require.NoError(t, err)

	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.ServeFile(t, "", "", "application/json", string(img))

	client := &client{
		compute: thclient.ServiceClient(),
		image:   thclient.ServiceClient(),
	}

	ctx := t.Context()
	props, err := client.GetImageProperties(ctx, "1da9661c-953e-424d-a1e5-834a8174b198")
	assert.NoError(err)
	if assert.NotNil(props) {
		assert.Equal("core", props.OSAdminUser)
	}

	t.Log(props)
}

func TestGetImageByName(t *testing.T) {
	assert := assert.New(t)

	img, err := os.ReadFile("../../testdata/image_list_one.json")
	require.NoError(t, err)

	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.ServeFile(t, "", "", "application/json", string(img))

	client := &client{
		compute: thclient.ServiceClient(),
		image:   thclient.ServiceClient(),
	}

	ctx := t.Context()
	imageRef, props, err := client.GetImageByName(ctx, "flatcar_production_openstack_3815.2.5_amd64.raw")
	assert.NoError(err)
	assert.Equal("463074fa-f5cb-4601-b5da-5c45b9aa9981", imageRef)
	if assert.NotNil(props) {
		assert.Equal("core", props.OSAdminUser)
	}

	t.Log(props)
}

func TestGetImageByName_Many(t *testing.T) {
	assert := assert.New(t)

	img, err := os.ReadFile("../../testdata/image_list_many.json")
	require.NoError(t, err)

	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.ServeFile(t, "", "", "application/json", string(img))

	client := &client{
		compute: thclient.ServiceClient(),
		image:   thclient.ServiceClient(),
	}

	ctx := t.Context()
	_, _, err = client.GetImageByName(ctx, "flatcar")
	assert.ErrorIs(err, gophercloud.ErrMultipleResourcesFound{Name: "flatcar", Count: 8, ResourceType: "image"})
}

// env.Parse applies an envDefault by overwriting whatever the field already
// holds, and New calls it after Init has copied the plugin's
// nova_microversion in. An envDefault on ComputeAPIVersion therefore
// discarded that value whenever OS_COMPUTE_API_VERSION was unset — silently,
// with the operator's configured microversion never reaching Nova.
// A cloud name wins over the OS_* variables, and Cloud carries an env tag
// of its own — so OS_CLOUD in the runner's environment supplies one whether
// or not the plugin config mentions it, and credentials injected as
// OS_USERNAME and OS_PASSWORD were read, parsed and quietly not used.
func TestEnvCloudConfigParse_FromEnvBeatsACloudName(t *testing.T) {
	cfg := EnvCloudConfig{
		CloudConfig: CloudConfig{Cloud: "a-cloud-in-no-file", ClientConfigFile: "/nonexistent/clouds.yaml"},
		FromEnv:     true,
		AuthURL:     "https://keystone.example/v3",
		Username:    "runner",
	}

	authOptions, _, _, err := cfg.Parse()

	require.NoError(t, err, "it must not have gone looking for a file")
	assert.Equal(t, "https://keystone.example/v3", authOptions.IdentityEndpoint)
	assert.Equal(t, "runner", authOptions.Username)
}

// Without it the same configuration goes to clouds.yaml, which is the
// behaviour auth_from_env exists to override.
func TestEnvCloudConfigParse_ACloudNameOtherwiseWins(t *testing.T) {
	cfg := EnvCloudConfig{
		CloudConfig: CloudConfig{Cloud: "a-cloud-in-no-file", ClientConfigFile: "/nonexistent/clouds.yaml"},
		AuthURL:     "https://keystone.example/v3",
		Username:    "runner",
	}

	_, _, _, err := cfg.Parse()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "clouds.yaml")
}

func TestHTTPOpts_MicroversionPrecedence(t *testing.T) {
	tests := []struct {
		name       string
		configured string
		envValue   string
		want       string
	}{
		{"nothing set falls back to the default", "", "", DefaultComputeAPIVersion},
		{"plugin config is honoured", "2.96", "", "2.96"},
		{"env var overrides the plugin config", "2.96", "2.90", "2.90"},
		{"env var alone is honoured", "", "2.90", "2.90"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envValue != "" {
				t.Setenv("OS_COMPUTE_API_VERSION", tc.envValue)
			} else {
				t.Setenv("OS_COMPUTE_API_VERSION", "")
				os.Unsetenv("OS_COMPUTE_API_VERSION")
			}

			cfg := &EnvCloudConfig{CloudConfig: CloudConfig{ComputeAPIVersion: tc.configured}}
			require.NoError(t, env.Parse(cfg))

			_, got := cfg.HTTPOpts()
			assert.Equal(t, tc.want, got)
		})
	}
}

// --- port ownership tags ---

// servePortCreate answers a port create with the fixed ID "port-1", so the
// tagging call that follows has something to address.
func servePortCreate(t *testing.T) {
	t.Helper()

	testhelper.Mux.HandleFunc("/ports", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "POST")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"port": {"id": "port-1", "name": "vm-1"}}`)
	})
}

func TestCreatePort_TagsTheNewPort(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	servePortCreate(t)

	var tagged []string
	testhelper.Mux.HandleFunc("/ports/port-1/tags", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "PUT")

		var body struct {
			Tags []string `json:"tags"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		tagged = body.Tags

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"tags": ["fleeting-plugin-openstack", "fleeting-cluster:asg"]}`)
	})

	c := &client{network: thclient.ServiceClient()}
	port, err := c.CreatePort(t.Context(), "net", "subnet", "vm-1", "desc",
		[]string{"fleeting-plugin-openstack", "fleeting-cluster:asg"}, nil)

	require.NoError(t, err)
	assert.Equal(t, []string{"fleeting-plugin-openstack", "fleeting-cluster:asg"}, tagged)
	assert.Equal(t, tagged, port.Tags, "the caller must see the tags the port actually carries")
}

// servePortCreateFailure answers POST /ports with a 500 while letting the
// same path still serve the recovery listing — Neutron made the port, the
// plugin never saw the response.
func servePortCreateFailure(t *testing.T, listBody string) {
	t.Helper()

	testhelper.Mux.HandleFunc("/ports", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		testhelper.TestMethod(t, r, "GET")
		testhelper.TestFormValues(t, r, map[string]string{"name": "vm-1-token"})
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, listBody)
	})
}

// A create can fail after Neutron has already made the port. The plugin
// never learns the ID, so without this the port could be neither tagged nor
// deleted — and an untagged port is one the sweep can never prove it owns.
// The name carries the instance's creation token, which is what makes the
// port findable again.
func TestCreatePort_RemovesAPortWhoseCreateResponseWasLost(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	servePortCreateFailure(t, `{"ports": [{"id": "port-1", "name": "vm-1-token"}]}`)

	deleted := false
	testhelper.Mux.HandleFunc("/ports/port-1", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "DELETE")
		deleted = true
		w.WriteHeader(http.StatusNoContent)
	})

	c := &client{network: thclient.ServiceClient()}
	port, err := c.CreatePort(t.Context(), "net", "subnet", "vm-1-token", "desc", []string{"a-tag"}, nil)

	require.Error(t, err)
	assert.Nil(t, port)
	assert.True(t, deleted, "the port the lost create left behind has to be removed")
}

// The recovery deletes; it must not delete a port that is doing its job. A
// tagged port is one an earlier attempt finished, and the sweep can reclaim
// it on its own; an attached one is in use whatever its name says.
func TestCreatePort_RecoveryLeavesTaggedAndAttachedPortsAlone(t *testing.T) {
	for _, tc := range []struct {
		name string
		port string
	}{
		{"tagged", `{"id": "port-1", "name": "vm-1-token", "tags": ["fleeting-plugin-openstack"]}`},
		{"attached", `{"id": "port-1", "name": "vm-1-token", "device_id": "server-1"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testhelper.SetupHTTP()
			defer testhelper.TeardownHTTP()

			servePortCreateFailure(t, `{"ports": [`+tc.port+`]}`)

			testhelper.Mux.HandleFunc("/ports/port-1", func(w http.ResponseWriter, _ *http.Request) {
				t.Error("the recovery deleted a port it had no business touching")
				w.WriteHeader(http.StatusNoContent)
			})

			c := &client{network: thclient.ServiceClient()}
			_, err := c.CreatePort(t.Context(), "net", "subnet", "vm-1-token", "desc", []string{"a-tag"}, nil)

			require.Error(t, err)
		})
	}
}

// The likeliest reason a create fails is the caller giving up mid-flight, so
// the search for what it left behind cannot run on the caller's context —
// it would inherit the cancellation and strand the port.
func TestCreatePort_RecoversAPortAfterTheCallerContextIsCancelled(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	testhelper.Mux.HandleFunc("/ports", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			// Neutron has the port; the caller gives up before the
			// response reaches it.
			cancel()
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ports": [{"id": "port-1", "name": "vm-1-token"}]}`)
	})

	deleted := false
	testhelper.Mux.HandleFunc("/ports/port-1", func(w http.ResponseWriter, _ *http.Request) {
		deleted = true
		w.WriteHeader(http.StatusNoContent)
	})

	c := &client{network: thclient.ServiceClient()}
	_, err := c.CreatePort(ctx, "net", "subnet", "vm-1-token", "desc", []string{"a-tag"}, nil)

	require.Error(t, err)
	assert.True(t, deleted, "a cancelled create is exactly the case worth recovering")
}

// Neutron cannot set tags in the create call, so there is a moment where the
// port exists untagged. A port the plugin cannot prove it owns is one the
// orphan sweep will never reclaim, so a failure here has to undo the create
// rather than leave it behind.
func TestCreatePort_RemovesThePortWhenTaggingFails(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	servePortCreate(t)

	testhelper.Mux.HandleFunc("/ports/port-1/tags", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	deleted := false
	testhelper.Mux.HandleFunc("/ports/port-1", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "DELETE")
		deleted = true
		w.WriteHeader(http.StatusNoContent)
	})

	c := &client{network: thclient.ServiceClient()}
	port, err := c.CreatePort(t.Context(), "net", "subnet", "vm-1", "desc", []string{"a-tag"}, nil)

	require.Error(t, err)
	assert.Nil(t, port)
	assert.True(t, deleted, "an untagged port would leak forever; the create has to be undone")
}

// The extension list says Neutron implements tags; policy says who may
// write them. A denial is a permanent answer, and the caller needs to know
// that rather than retry a create that will fail the same way every time.
func TestCreatePort_ReportsATagWriteThePolicyForbids(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	servePortCreate(t)

	testhelper.Mux.HandleFunc("/ports/port-1/tags", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})

	deleted := false
	testhelper.Mux.HandleFunc("/ports/port-1", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "DELETE")
		deleted = true
		w.WriteHeader(http.StatusNoContent)
	})

	c := &client{network: thclient.ServiceClient()}
	_, err := c.CreatePort(t.Context(), "net", "subnet", "vm-1-token", "desc", []string{"a-tag"}, nil)

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPortTagsForbidden)
	assert.True(t, deleted, "the untagged port still has to go; the caller makes a fresh one without tags")
}

// Switching tagging off is the caller's answer to a denied tag write, and
// it retires the orphan sweep with it. That is only safe once the port this
// attempt made is gone — so when the compensating delete fails too, the
// error has to say the port is still out there, or the caller downgrades
// and strands it for good.
func TestCreatePort_SaysSoWhenTheUntaggedPortCouldNotBeRemoved(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	servePortCreate(t)

	testhelper.Mux.HandleFunc("/ports/port-1/tags", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	testhelper.Mux.HandleFunc("/ports/port-1", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
	})

	c := &client{network: thclient.ServiceClient()}
	_, err := c.CreatePort(t.Context(), "net", "subnet", "vm-1-token", "desc", []string{"a-tag"}, nil)

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPortTagsForbidden, "the denial is still what happened")
	assert.ErrorIs(t, err, ErrUntaggedPortLeft, "and the port it made is still holding an address")
}

// A port Neutron says it no longer has is a port that was removed. The
// compensating delete races anything else clearing the subnet, and a 404
// there is the outcome it wanted — not a cleanup failure that would hold
// the caller's downgrade back forever.
func TestCreatePort_APortAlreadyGoneCountsAsRemoved(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	servePortCreate(t)

	testhelper.Mux.HandleFunc("/ports/port-1/tags", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	testhelper.Mux.HandleFunc("/ports/port-1", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	c := &client{network: thclient.ServiceClient()}
	_, err := c.CreatePort(t.Context(), "net", "subnet", "vm-1-token", "desc", []string{"a-tag"}, nil)

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPortTagsForbidden)
	assert.NotErrorIs(t, err, ErrUntaggedPortLeft, "nothing was left behind, so the caller may downgrade")
}

// A tag write that fails for any other reason is not a statement about
// permissions, and must not be mistaken for one.
func TestCreatePort_ADifferentTagFailureIsNotAPolicyDenial(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	servePortCreate(t)

	testhelper.Mux.HandleFunc("/ports/port-1/tags", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	testhelper.Mux.HandleFunc("/ports/port-1", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	c := &client{network: thclient.ServiceClient()}
	_, err := c.CreatePort(t.Context(), "net", "subnet", "vm-1-token", "desc", []string{"a-tag"}, nil)

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrPortTagsForbidden)
}

// The likeliest reason tagging fails at all is that the caller's context was
// cancelled between the two requests — a scale-up abandoned mid-flight. The
// compensating delete has to run on a context of its own, or it inherits the
// cancellation and strands exactly the port it exists to remove.
func TestCreatePort_RemovesThePortWhenTheCallerContextIsCancelled(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	servePortCreate(t)

	testhelper.Mux.HandleFunc("/ports/port-1/tags", func(w http.ResponseWriter, _ *http.Request) {
		// The create is done and the port exists; the caller gives up
		// before it can be tagged. Everything from here sees a dead
		// context, which is the whole scenario.
		cancel()

		w.WriteHeader(http.StatusInternalServerError)
	})

	deleted := false
	testhelper.Mux.HandleFunc("/ports/port-1", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "DELETE")
		deleted = true
		w.WriteHeader(http.StatusNoContent)
	})

	c := &client{network: thclient.ServiceClient()}
	_, err := c.CreatePort(ctx, "net", "subnet", "vm-1", "desc", []string{"a-tag"}, nil)

	require.Error(t, err)
	assert.True(t, deleted, "a cancelled create must still take its untagged port with it")
}

// When the cleanup fails too the port really is stranded, and the error has
// to name it — that is the operator's only pointer to it.
func TestCreatePort_ReportsThePortItCouldNeitherTagNorRemove(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	servePortCreate(t)

	testhelper.Mux.HandleFunc("/ports/port-1/tags", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	testhelper.Mux.HandleFunc("/ports/port-1", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	c := &client{network: thclient.ServiceClient()}
	_, err := c.CreatePort(t.Context(), "net", "subnet", "vm-1", "desc", []string{"a-tag"}, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "port-1")
	assert.Contains(t, err.Error(), "delete it by hand")
}

// Without tags there is nothing to fail, so a group whose ports Nova creates
// is unaffected.
func TestCreatePort_SkipsTaggingWhenThereAreNoTags(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	servePortCreate(t)
	testhelper.Mux.HandleFunc("/ports/port-1/tags", func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("tagging must not be attempted when no tags were asked for")
	})

	c := &client{network: thclient.ServiceClient()}
	port, err := c.CreatePort(t.Context(), "net", "subnet", "vm-1", "desc", nil, nil)

	require.NoError(t, err)
	assert.Equal(t, "port-1", port.ID)
}

func TestSupportsPortTags(t *testing.T) {
	tests := []struct {
		name      string
		available map[string]bool
		want      bool
	}{
		{"the current alias", map[string]bool{"standard-attr-tag": true}, true},
		{"the older alias Neutron shipped tags under", map[string]bool{"tag-ext": true}, true},
		{"neither", nil, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testhelper.SetupHTTP()
			defer testhelper.TeardownHTTP()

			for _, alias := range []string{"standard-attr-tag", "tag-ext"} {
				testhelper.Mux.HandleFunc("/extensions/"+alias, func(w http.ResponseWriter, _ *http.Request) {
					if !tc.available[alias] {
						w.WriteHeader(http.StatusNotFound)

						return
					}

					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"extension": {"alias": %q}}`, alias)
				})
			}

			c := &client{network: thclient.ServiceClient()}
			got, err := c.SupportsPortTags(t.Context())

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// --- proactive token renewal ---

// tokenClient builds a client whose provider holds a Keystone v3 auth result
// expiring at expiresAt, and reports how often reauthentication was asked for.
// A nil expiresAt leaves the provider without an auth result, standing in for
// a token gophercloud cannot date.
func tokenClient(t *testing.T, expiresAt *time.Time, reauthErr error) (*client, *int) {
	t.Helper()

	provider := new(gophercloud.ProviderClient)
	provider.UseTokenLock()

	reauths := 0
	provider.ReauthFunc = func(_ context.Context) error {
		reauths++

		return reauthErr
	}

	if expiresAt != nil {
		var result tokens.CreateResult
		result.Body = map[string]any{
			"token": map[string]any{"expires_at": expiresAt.Format(time.RFC3339Nano)},
		}
		result.Header = http.Header{"X-Subject-Token": []string{"current-token"}}

		require.NoError(t, provider.SetTokenAndAuthResult(result))
	}

	return &client{provider: provider}, &reauths
}

func TestEnsureTokenValidFor(t *testing.T) {
	inAnHour := time.Now().Add(time.Hour)
	inTwoMinutes := time.Now().Add(2 * time.Minute)
	fiveMinutesAgo := time.Now().Add(-5 * time.Minute)

	tests := []struct {
		name        string
		expiresAt   *time.Time
		minValidity time.Duration
		wantReauths int
	}{
		{"a token with plenty of life left is kept", &inAnHour, 10 * time.Minute, 0},
		{"a token expiring inside the window is renewed", &inTwoMinutes, 10 * time.Minute, 1},
		{"an already-expired token is renewed", &fiveMinutesAgo, 10 * time.Minute, 1},
		{"a zero window disables the check", &inTwoMinutes, 0, 0},
		{"an undatable token is left to the 401 retry", nil, 10 * time.Minute, 0},
		{"always renews a token with plenty of life left", &inAnHour, AlwaysRenewToken, 1},
		{"always renews an undatable token too", nil, AlwaysRenewToken, 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, reauths := tokenClient(t, tc.expiresAt, nil)

			assert.NoError(t, c.EnsureTokenValidFor(t.Context(), tc.minValidity))
			assert.Equal(t, tc.wantReauths, *reauths)
		})
	}
}

// Increase creates instances one at a time, so scaling up by three makes
// three consecutive create calls. Unconditional renewal must not mean one
// token per instance.
func TestEnsureTokenValidFor_AlwaysRenewsForEveryCreate(t *testing.T) {
	inAnHour := time.Now().Add(time.Hour)
	c, reauths := tokenClient(t, &inAnHour, nil)

	require.NoError(t, c.EnsureTokenValidFor(t.Context(), AlwaysRenewToken))
	require.Equal(t, 1, *reauths)

	// Increase creates serially, so a scale-up runs several of these
	// through here inside a minute. "always" promises each of them a token
	// issued for it, not the one the create before it got.
	require.NoError(t, c.EnsureTokenValidFor(t.Context(), AlwaysRenewToken))
	assert.Equal(t, 2, *reauths)
}

// A token_min_validity longer than the cloud's token lifetime can never be
// satisfied: the replacement is already too short when it arrives. Without
// the freshness window every call would fetch another one.
func TestEnsureTokenValidFor_ADurationDoesNotHammerKeystone(t *testing.T) {
	inTwoMinutes := time.Now().Add(2 * time.Minute)
	c, reauths := tokenClient(t, &inTwoMinutes, nil)

	require.NoError(t, c.EnsureTokenValidFor(t.Context(), 10*time.Minute))
	require.Equal(t, 1, *reauths)

	require.NoError(t, c.EnsureTokenValidFor(t.Context(), 10*time.Minute))
	assert.Equal(t, 1, *reauths, "a second renewal moments later would buy nothing")
}

// The freshness window does not extend to the token New authenticated with:
// that token may have been handed to gophercloud rather than issued to it,
// so the first request renews even though startup was seconds ago.
func TestEnsureTokenValidFor_RenewsBeforeTheFirstRequest(t *testing.T) {
	inTwoMinutes := time.Now().Add(2 * time.Minute)
	c, reauths := tokenClient(t, &inTwoMinutes, nil)
	require.Zero(t, c.lastAuth.Load(), "a client fresh from New has performed no renewal of its own")

	require.NoError(t, c.EnsureTokenValidFor(t.Context(), 10*time.Minute))
	assert.Equal(t, 1, *reauths)
}

// Renewal runs on the context of the call it protects, and for a create
// that is the provisioner's, which fleeting builds with context.Background
// and never gives a deadline. A Keystone that accepts the connection and
// then says nothing would otherwise stall every create behind it.
func TestEnsureTokenValidFor_BoundsTheRenewal(t *testing.T) {
	var (
		deadline    time.Time
		hadDeadline bool
	)

	provider := new(gophercloud.ProviderClient)
	provider.UseTokenLock()
	provider.ReauthFunc = func(ctx context.Context) error {
		deadline, hadDeadline = ctx.Deadline()

		return nil
	}

	c := &client{provider: provider}

	require.NoError(t, c.EnsureTokenValidFor(t.Context(), AlwaysRenewToken))
	require.True(t, hadDeadline, "the renewal must not inherit an undelimited context")

	// Measured after the call, so the deadline is already partly spent: it
	// can only be under the bound, never at it.
	assert.LessOrEqual(t, time.Until(deadline), tokenRenewalTimeout)
}

// Running out of time is a failure like any other: the token in hand still
// works, so the create goes ahead on it rather than being refused because
// Keystone was slow.
func TestEnsureTokenValidFor_ARenewalThatTimesOutIsDeferrable(t *testing.T) {
	inAnHour := time.Now().Add(time.Hour)
	c, _ := tokenClient(t, &inAnHour, context.DeadlineExceeded)

	err := c.EnsureTokenValidFor(t.Context(), AlwaysRenewToken)

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRenewalDeferred)
}

// Every OpenStack call the plugin makes goes through this client, and the
// contexts above it carry no deadline. Without a timeout here a single
// endpoint that stops answering hangs the goroutine that drives all
// scaling.
func TestNewHTTPClient_BoundsEveryRequest(t *testing.T) {
	assert.Equal(t, openStackRequestTimeout, NewHTTPClient(nil).Timeout)
}

// A renewal that fails over a token which has not expired is recoverable:
// the caller can go ahead on the token it already has, which is what it would
// have done before proactive renewal existed.
func TestEnsureTokenValidFor_FailureOverAValidTokenIsDeferrable(t *testing.T) {
	expiresAt := time.Now().Add(time.Minute)
	c, reauths := tokenClient(t, &expiresAt, errors.New("keystone is rate limiting"))

	err := c.EnsureTokenValidFor(t.Context(), 10*time.Minute)

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRenewalDeferred)
	assert.Contains(t, err.Error(), "keystone is rate limiting", "the cause must survive wrapping")
	assert.Equal(t, 1, *reauths)
}

// Once the token has actually expired there is nothing to fall back on, so
// the failure is terminal and must not be marked deferrable.
func TestEnsureTokenValidFor_FailureOverAnExpiredTokenIsTerminal(t *testing.T) {
	expiresAt := time.Now().Add(-time.Minute)
	c, _ := tokenClient(t, &expiresAt, errors.New("keystone is down"))

	err := c.EnsureTokenValidFor(t.Context(), 10*time.Minute)

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrRenewalDeferred)
	assert.Contains(t, err.Error(), "keystone is down")
}

// An undatable token cannot be shown to be usable, so a failed renewal there
// is terminal too.
func TestEnsureTokenValidFor_FailureOverAnUndatableTokenIsTerminal(t *testing.T) {
	c, _ := tokenClient(t, nil, errors.New("keystone is down"))

	err := c.EnsureTokenValidFor(t.Context(), AlwaysRenewToken)

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrRenewalDeferred)
}

// gophercloud installs no ReauthFunc for credentials that cannot
// re-authenticate (TOTP passcode auth), and Reauthenticate then reports
// success without doing anything. Renewal must not claim to have happened.
func TestEnsureTokenValidFor_DoesNothingWhenReauthIsUnavailable(t *testing.T) {
	expiresAt := time.Now().Add(time.Minute)
	c, reauths := tokenClient(t, &expiresAt, nil)
	c.provider.ReauthFunc = nil

	require.False(t, c.CanRenewToken())
	require.NoError(t, c.EnsureTokenValidFor(t.Context(), AlwaysRenewToken))
	assert.Equal(t, 0, *reauths)
	assert.Zero(t, c.lastAuth.Load(), "a renewal that never happened must not be recorded as one")
}

func TestTokenValidFor(t *testing.T) {
	expiresAt := time.Now().Add(30 * time.Minute)
	c, _ := tokenClient(t, &expiresAt, nil)

	life, ok := c.TokenValidFor()
	require.True(t, ok)
	assert.InDelta(t, (30 * time.Minute).Seconds(), life.Seconds(), 5)

	undatable, _ := tokenClient(t, nil, nil)
	_, ok = undatable.TokenValidFor()
	assert.False(t, ok)
}

// OS_TOKEN is a credential like any other, and nothing else reads it:
// gophercloud has no notion of the variable, so without this field a
// runner given one authenticates as nobody and Init fails asking for a
// username.
func TestEnvCloudConfigParse_ReadsAPreIssuedToken(t *testing.T) {
	t.Setenv("OS_AUTH_URL", "https://keystone.example/v3")
	t.Setenv("OS_TOKEN", "gAAAAAB-someone-elses-token")

	cfg := &EnvCloudConfig{FromEnv: true}
	require.NoError(t, env.Parse(cfg))

	authOptions, _, _, err := cfg.Parse()

	require.NoError(t, err)
	assert.Equal(t, "gAAAAAB-someone-elses-token", authOptions.TokenID)
}

// writeSelfSignedCert writes a throwaway CA certificate and its key, so a
// test can point OS_CACERT and OS_CERT/OS_KEY at something real.
func writeSelfSignedCert(t *testing.T) (certPath, keyPath string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "fleeting-plugin-openstack test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)

	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	dir := t.TempDir()
	certPath, keyPath = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")

	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))

	return certPath, keyPath
}

// gophercloud's clouds.yaml reader honours OS_CACERT, OS_CERT and OS_KEY
// ahead of the file's own keys, so before this the very same variables were
// applied or ignored depending on nothing but which credential source the
// runner used — and auth_from_env exists to send operators down the one
// that ignored them.
func TestEnvCloudConfigParse_HonoursTheTLSEnvironment(t *testing.T) {
	certPath, keyPath := writeSelfSignedCert(t)

	cfg := &EnvCloudConfig{
		FromEnv:        true,
		AuthURL:        "https://keystone.example/v3",
		CACertFile:     certPath,
		ClientCertFile: certPath,
		ClientKeyFile:  keyPath,
	}

	_, _, tlsCfg, err := cfg.Parse()

	require.NoError(t, err)
	require.NotNil(t, tlsCfg, "a private CA was configured and went nowhere")
	assert.NotNil(t, tlsCfg.RootCAs, "OS_CACERT did not reach the transport")
	assert.Len(t, tlsCfg.Certificates, 1, "the client certificate did not reach the transport")
	assert.False(t, tlsCfg.InsecureSkipVerify)
}

func TestEnvCloudConfigParse_OSInsecureSkipsVerification(t *testing.T) {
	cfg := &EnvCloudConfig{FromEnv: true, AuthURL: "https://keystone.example/v3", Insecure: true}

	_, _, tlsCfg, err := cfg.Parse()

	require.NoError(t, err)
	require.NotNil(t, tlsCfg)
	assert.True(t, tlsCfg.InsecureSkipVerify)
}

// Half a client certificate is a misconfiguration worth naming, not one to
// discover as a handshake failure against the cloud.
func TestEnvCloudConfigParse_RejectsHalfAClientCertificate(t *testing.T) {
	certPath, keyPath := writeSelfSignedCert(t)

	tests := []struct {
		name     string
		cfg      EnvCloudConfig
		wantText string
	}{
		{"cert without key", EnvCloudConfig{ClientCertFile: certPath}, "OS_KEY is missing"},
		{"key without cert", EnvCloudConfig{ClientKeyFile: keyPath}, "OS_CERT is missing"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.FromEnv = true
			cfg.AuthURL = "https://keystone.example/v3"

			_, _, _, err := cfg.Parse()

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantText)
		})
	}
}

// Nothing configured has to stay nothing configured: a nil TLS config is
// what leaves the transport on the system trust store, exactly as before
// any of this existed.
func TestEnvCloudConfigParse_LeavesTheTransportAloneByDefault(t *testing.T) {
	cfg := &EnvCloudConfig{FromEnv: true, AuthURL: "https://keystone.example/v3", Username: "runner"}

	_, _, tlsCfg, err := cfg.Parse()

	require.NoError(t, err)
	assert.Nil(t, tlsCfg)
}

func TestEnvCloudConfigParse_ReportsAnUnreadableCACert(t *testing.T) {
	cfg := &EnvCloudConfig{FromEnv: true, AuthURL: "https://keystone.example/v3", CACertFile: "/nonexistent/ca.pem"}

	_, _, _, err := cfg.Parse()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "OS_CACERT")
}

// serveKeystone stands in for the identity endpoint, answering any
// authentication with a token that expires in an hour.
func serveKeystone(t *testing.T) string {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/v3/auth/tokens", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Subject-Token", "issued-token")
		w.Header().Set("Content-Type", "application/json")

		// A password is exchanged for a token with a POST; a token
		// already in hand is validated with a GET, and the two answer
		// with different codes.
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusCreated)
		}

		body := map[string]any{"token": map[string]any{
			"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339Nano),
			"catalog":    []any{},
		}}

		// Not require: this runs on the server's goroutine, where
		// FailNow is not allowed. A write that fails surfaces as the
		// authentication error the test is about to assert on anyway.
		_ = json.NewEncoder(w).Encode(body)
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return server.URL + "/v3"
}

// A pre-issued token cannot be renewed into a longer-lived one — Keystone
// gives a token issued from a token the original's expiry — so the plugin
// withholds the ReauthFunc rather than spending a Keystone round trip per
// create on it. CanRenewToken then reports the truth, which is what makes
// Init warn instead of leaving it to be inferred from a create that failed.
func TestNewProviderClient_APreIssuedTokenCannotRenew(t *testing.T) {
	authURL := serveKeystone(t)

	tests := []struct {
		name         string
		cfg          EnvCloudConfig
		wantCanRenew bool
	}{
		{
			"a password can be presented again",
			EnvCloudConfig{Username: "runner", Password: "s3cret", UserDomainName: "Default"},
			true,
		},
		{"a token cannot", EnvCloudConfig{Token: "gAAAAAB-someone-elses-token"}, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.FromEnv = true
			cfg.AuthURL = authURL

			providerClient, _, err := NewProviderClient(t.Context(), &cfg, &CloudOpts{AllowReauth: true})

			require.NoError(t, err)
			assert.Equal(t, tc.wantCanRenew, (&client{provider: providerClient}).CanRenewToken())
		})
	}
}

func TestGetFlavorByName(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.Mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "GET")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"flavors": [{"id": "flavor-1", "name": "m1.small"}]}`)
	})

	client := &client{compute: thclient.ServiceClient()}

	ref, err := client.GetFlavorByName(t.Context(), "m1.small")
	require.NoError(t, err)
	assert.Equal(t, "flavor-1", ref)
}

func TestGetFlavorByName_NotFound(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.Mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"flavors": []}`)
	})

	client := &client{compute: thclient.ServiceClient()}

	_, err := client.GetFlavorByName(t.Context(), "m1.huge")
	assert.ErrorIs(t, err, gophercloud.ErrResourceNotFound{Name: "m1.huge", ResourceType: "flavor"})
}

func TestGetFlavorByName_Many(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.Mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"flavors": [{"id": "1", "name": "m1.small"}, {"id": "2", "name": "m1.small"}]}`)
	})

	client := &client{compute: thclient.ServiceClient()}

	_, err := client.GetFlavorByName(t.Context(), "m1.small")
	assert.ErrorIs(t, err, gophercloud.ErrMultipleResourcesFound{Name: "m1.small", Count: 2, ResourceType: "flavor"})
}

func TestListServers(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.Mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "GET")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"servers": [{"id": "srv-1", "status": "ACTIVE"}]}`)
	})

	client := &client{compute: thclient.ServiceClient()}

	srvs, err := client.ListServers(t.Context())
	require.NoError(t, err)
	require.Len(t, srvs, 1)
	assert.Equal(t, "srv-1", srvs[0].ID)
}

func TestListServers_Error(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.Mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	client := &client{compute: thclient.ServiceClient()}

	_, err := client.ListServers(t.Context())
	assert.Error(t, err)
}

func TestGetServer(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.Mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "GET")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"server": {"id": "srv-1", "status": "ACTIVE"}}`)
	})

	client := &client{compute: thclient.ServiceClient()}

	srv, err := client.GetServer(t.Context(), "srv-1")
	require.NoError(t, err)
	assert.Equal(t, "srv-1", srv.ID)
	assert.Equal(t, "ACTIVE", srv.Status)
}

func TestCreateServer(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.Mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "POST")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"server": {"id": "srv-1"}}`)
	})

	client := &client{compute: thclient.ServiceClient()}

	spec := servers.CreateOpts{Name: "vm-1", ImageRef: "image-uuid", FlavorRef: "flavor-uuid"}
	srv, err := client.CreateServer(t.Context(), spec, nil)
	require.NoError(t, err)
	assert.Equal(t, "srv-1", srv.ID)
}

func TestDeleteServer(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.Mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "DELETE")
		w.WriteHeader(http.StatusNoContent)
	})

	client := &client{compute: thclient.ServiceClient()}

	err := client.DeleteServer(t.Context(), "srv-1")
	assert.NoError(t, err)
}

func TestShowServerConsoleOutput(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.Mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "POST")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"output": "cloud-init finished"}`)
	})

	client := &client{compute: thclient.ServiceClient()}

	out, err := client.ShowServerConsoleOutput(t.Context(), "srv-1")
	require.NoError(t, err)
	assert.Equal(t, "cloud-init finished", out)
}

func TestDeletePort(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.Mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "DELETE")
		w.WriteHeader(http.StatusNoContent)
	})

	client := &client{network: thclient.ServiceClient()}

	err := client.DeletePort(t.Context(), "port-1")
	assert.NoError(t, err)
}

func TestListPortsByDeviceID(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.Mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "GET")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ports": [{"id": "port-1", "device_id": "srv-1"}]}`)
	})

	client := &client{network: thclient.ServiceClient()}

	got, err := client.ListPortsByDeviceID(t.Context(), "srv-1")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "port-1", got[0].ID)
}

func TestListPortsByDeviceID_Error(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.Mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	client := &client{network: thclient.ServiceClient()}

	_, err := client.ListPortsByDeviceID(t.Context(), "srv-1")
	assert.Error(t, err)
}

// writeCloudsYAML writes a minimal clouds.yaml with a single cloud entry and
// returns its path, for CloudConfig.Parse tests that need a real file (it
// doesn't hit the network — Parse just reads and decodes YAML).
func writeCloudsYAML(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "clouds.yaml")
	content := `
clouds:
  testcloud:
    auth:
      auth_url: https://example.com:5000/v3
      username: demo
      password: secret
      project_name: demo-project
      user_domain_name: Default
    region_name: RegionOne
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestCloudConfigParse(t *testing.T) {
	path := writeCloudsYAML(t)
	cfg := &CloudConfig{Cloud: "testcloud", ClientConfigFile: path}

	authOpts, endpointOpts, _, err := cfg.Parse()
	require.NoError(t, err)

	assert.Equal(t, "https://example.com:5000/v3", authOpts.IdentityEndpoint)
	assert.Equal(t, "demo", authOpts.Username)
	assert.Equal(t, "secret", authOpts.Password)
	assert.Equal(t, "demo-project", authOpts.TenantName)
	assert.Equal(t, "RegionOne", endpointOpts.Region)
}

func TestCloudConfigParse_RegionAndEndpointTypeOverride(t *testing.T) {
	path := writeCloudsYAML(t)
	cfg := &CloudConfig{Cloud: "testcloud", ClientConfigFile: path, RegionName: "RegionTwo", EndpointType: "internal"}

	_, endpointOpts, _, err := cfg.Parse()
	require.NoError(t, err)

	assert.Equal(t, "RegionTwo", endpointOpts.Region, "explicit region_name must override clouds.yaml")
	assert.Equal(t, gophercloud.Availability("internal"), endpointOpts.Availability)
}

func TestCloudConfigParse_UnknownCloudErrors(t *testing.T) {
	path := writeCloudsYAML(t)
	cfg := &CloudConfig{Cloud: "does-not-exist", ClientConfigFile: path}

	_, _, _, err := cfg.Parse()
	assert.Error(t, err)
}

func TestEnvCloudConfigParse_NoCloudUsesDirectFields(t *testing.T) {
	cfg := &EnvCloudConfig{
		AuthURL:     "https://example.com:5000/v3",
		Username:    "env-user",
		Password:    "env-pass",
		ProjectName: "env-project",
		CloudConfig: CloudConfig{RegionName: "RegionOne"},
	}

	authOpts, endpointOpts, tlsCfg, err := cfg.Parse()
	require.NoError(t, err)

	assert.Equal(t, "https://example.com:5000/v3", authOpts.IdentityEndpoint)
	assert.Equal(t, "env-user", authOpts.Username)
	assert.Equal(t, "env-project", authOpts.TenantName)
	assert.Equal(t, "RegionOne", endpointOpts.Region)
	assert.Nil(t, tlsCfg, "direct env auth has no clouds.yaml CA bundle to carry a TLS config")
}

func TestEnvCloudConfigParse_CloudDelegatesToCloudConfig(t *testing.T) {
	path := writeCloudsYAML(t)
	cfg := &EnvCloudConfig{CloudConfig: CloudConfig{Cloud: "testcloud", ClientConfigFile: path}}

	authOpts, _, _, err := cfg.Parse()
	require.NoError(t, err)
	assert.Equal(t, "demo", authOpts.Username)
	assert.Equal(t, "demo-project", authOpts.TenantName)
}

// EnvCloudConfig.ProjectName/ProjectID must win over whatever clouds.yaml
// set, and the two are mutually exclusive (setting one clears the other) so
// gophercloud doesn't reject the auth request for specifying both a tenant
// name and a tenant ID.
func TestEnvCloudConfigParse_ProjectOverridePrecedence(t *testing.T) {
	path := writeCloudsYAML(t)

	t.Run("ProjectName overrides and clears TenantID", func(t *testing.T) {
		cfg := &EnvCloudConfig{
			CloudConfig: CloudConfig{Cloud: "testcloud", ClientConfigFile: path},
			ProjectName: "override-project",
		}
		authOpts, _, _, err := cfg.Parse()
		require.NoError(t, err)
		assert.Equal(t, "override-project", authOpts.TenantName)
		assert.Empty(t, authOpts.TenantID)
	})

	t.Run("ProjectID overrides and clears TenantName", func(t *testing.T) {
		cfg := &EnvCloudConfig{
			CloudConfig: CloudConfig{Cloud: "testcloud", ClientConfigFile: path},
			ProjectID:   "override-project-id",
		}
		authOpts, _, _, err := cfg.Parse()
		require.NoError(t, err)
		assert.Equal(t, "override-project-id", authOpts.TenantID)
		assert.Empty(t, authOpts.TenantName)
	})
}
