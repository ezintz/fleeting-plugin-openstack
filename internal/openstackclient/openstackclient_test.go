package openstackclient

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/caarlos0/env/v11"
	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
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

func TestCreatePort(t *testing.T) {
	testhelper.SetupHTTP()
	defer testhelper.TeardownHTTP()

	testhelper.Mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		testhelper.TestMethod(t, r, "POST")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"port": {"id": "port-1", "network_id": "net-1"}}`)
	})

	client := &client{network: thclient.ServiceClient()}

	p, err := client.CreatePort(t.Context(), "net-1", "subnet-1", "fleeting-plugin-openstack", []string{"sg-1"})
	require.NoError(t, err)
	assert.Equal(t, "port-1", p.ID)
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

// GetImageByMetadata queries the fixed link-local metadata service address
// (169.254.169.254) rather than a client-configured endpoint, so it can't be
// exercised against the testhelper fake server the way the other client
// methods are without changing production code to make that URL
// injectable. It has no coverage elsewhere either: the real-cloud
// TestProvisioning acceptance suite resolves its image by name.
