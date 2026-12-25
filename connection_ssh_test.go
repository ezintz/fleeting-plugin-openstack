package fpoc

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

func TestInitSSHKey_GeneratesDynamicKeyWhenNoneSupplied(t *testing.T) {
	g := &InstanceGroup{}
	settings := &provider.Settings{}

	err := g.initSSHKey(t.Context(), hclog.NewNullLogger(), settings)
	require.NoError(t, err)

	assert.NotEmpty(t, settings.Key, "a private key must be generated and stored back on settings")
	assert.True(t, strings.HasPrefix(g.sshPubKey, "ssh-rsa "), "public key must be an ssh-rsa authorized_keys line")

	block, _ := pem.Decode(settings.Key)
	require.NotNil(t, block, "settings.Key must be a valid PEM block")
	priv, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	require.NoError(t, err)

	pub, err := ssh.NewPublicKey(&priv.PublicKey)
	require.NoError(t, err)
	assert.Equal(t, string(ssh.MarshalAuthorizedKey(pub)), g.sshPubKey,
		"the reported public key must match the generated private key")
}

func TestInitSSHKey_ReusesSuppliedKey(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	pemKey := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(rsaKey),
	})

	g := &InstanceGroup{}
	settings := &provider.Settings{ConnectorConfig: provider.ConnectorConfig{Key: pemKey}}

	err = g.initSSHKey(t.Context(), hclog.NewNullLogger(), settings)
	require.NoError(t, err)

	assert.Equal(t, pemKey, settings.Key, "a supplied key must not be regenerated")

	pub, err := ssh.NewPublicKey(&rsaKey.PublicKey)
	require.NoError(t, err)
	assert.Equal(t, string(ssh.MarshalAuthorizedKey(pub)), g.sshPubKey)
}

func TestInitSSHKey_MalformedKeyErrors(t *testing.T) {
	g := &InstanceGroup{}
	settings := &provider.Settings{ConnectorConfig: provider.ConnectorConfig{Key: []byte("not a pem key")}}

	err := g.initSSHKey(t.Context(), hclog.NewNullLogger(), settings)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading private key")
}
