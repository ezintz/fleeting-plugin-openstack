package fpoc

import (
	"crypto/dsa" //nolint:staticcheck // deliberately deprecated: dsa.PrivateKey lacking Public() is the only reachable way to hit initSSHKey's !ok branch
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"math/big"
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

// dsa.PrivateKey has no Public() method, so ssh.ParseRawPrivateKey succeeding
// on a legacy "DSA PRIVATE KEY" PEM block still can't satisfy PrivPub — this
// is the only reachable way to exercise that branch.
func TestInitSSHKey_KeyWithoutPublicMethodErrors(t *testing.T) {
	g := &InstanceGroup{}
	settings := &provider.Settings{ConnectorConfig: provider.ConnectorConfig{Key: dsaPrivateKeyPEM(t)}}

	err := g.initSSHKey(t.Context(), hclog.NewNullLogger(), settings)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "doesn't export PublicKey")
}

func dsaPrivateKeyPEM(t *testing.T) []byte {
	t.Helper()

	var params dsa.Parameters
	require.NoError(t, dsa.GenerateParameters(&params, rand.Reader, dsa.L1024N160))

	var priv dsa.PrivateKey
	priv.Parameters = params
	require.NoError(t, dsa.GenerateKey(&priv, rand.Reader))

	der, err := asn1.Marshal(struct {
		Version int
		P, Q, G *big.Int
		Pub     *big.Int
		Priv    *big.Int
	}{0, priv.P, priv.Q, priv.G, priv.Y, priv.X})
	require.NoError(t, err)

	return pem.EncodeToMemory(&pem.Block{Type: "DSA PRIVATE KEY", Bytes: der})
}
