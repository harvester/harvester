package virtualmachine

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	kubevirtv1 "kubevirt.io/api/core/v1"
)

func TestMaxAccessCredentialSecretNameLength(t *testing.T) {
	assert.Equal(t, 51, MaxAccessCredentialSecretNameLength)
}

func TestGetAccessCredentialSecretName(t *testing.T) {
	secret := &kubevirtv1.AccessCredentialSecretSource{SecretName: "s"}

	assert.Equal(t, "s", GetAccessCredentialSecretName(kubevirtv1.AccessCredential{
		SSHPublicKey: &kubevirtv1.SSHPublicKeyAccessCredential{Source: kubevirtv1.SSHPublicKeyAccessCredentialSource{Secret: secret}},
	}))
	assert.Equal(t, "s", GetAccessCredentialSecretName(kubevirtv1.AccessCredential{
		UserPassword: &kubevirtv1.UserPasswordAccessCredential{Source: kubevirtv1.UserPasswordAccessCredentialSource{Secret: secret}},
	}))
	assert.Empty(t, GetAccessCredentialSecretName(kubevirtv1.AccessCredential{}))
	assert.Empty(t, GetAccessCredentialSecretName(kubevirtv1.AccessCredential{
		SSHPublicKey: &kubevirtv1.SSHPublicKeyAccessCredential{},
	}))
}

func TestValidateAccessCredentialSecretName(t *testing.T) {
	volumeName, errs := ValidateAccessCredentialSecretName("vm-abcde")
	assert.Equal(t, "vm-abcde"+AccessCredentialVolumeSuffix, volumeName)
	assert.Empty(t, errs)

	_, errs = ValidateAccessCredentialSecretName(strings.Repeat("a", MaxAccessCredentialSecretNameLength))
	assert.Empty(t, errs)

	_, errs = ValidateAccessCredentialSecretName(strings.Repeat("a", MaxAccessCredentialSecretNameLength+1))
	assert.NotEmpty(t, errs)

	_, errs = ValidateAccessCredentialSecretName("web.example")
	assert.NotEmpty(t, errs)
}

func TestSafeAccessCredentialSecretName(t *testing.T) {
	assertValid := func(t *testing.T, name string) {
		t.Helper()
		_, errs := ValidateAccessCredentialSecretName(name)
		assert.Empty(t, errs, name)
	}

	t.Run("valid names are unchanged", func(t *testing.T) {
		assert.Equal(t, "vm-cred", SafeAccessCredentialSecretName("vm-cred"))
		maxName := strings.Repeat("a", MaxAccessCredentialSecretNameLength)
		assert.Equal(t, maxName, SafeAccessCredentialSecretName(maxName))
	})

	t.Run("long names are shortened", func(t *testing.T) {
		long := strings.Repeat("a", 60)
		name := SafeAccessCredentialSecretName(long)
		assert.LessOrEqual(t, len(name), MaxAccessCredentialSecretNameLength)
		assertValid(t, name)
		assert.Equal(t, name, SafeAccessCredentialSecretName(long), "must be deterministic")
		assert.NotEqual(t, name, SafeAccessCredentialSecretName(long+"b"))
	})

	t.Run("dots are replaced", func(t *testing.T) {
		name := SafeAccessCredentialSecretName("copy.example-cred")
		assert.True(t, strings.HasPrefix(name, "copy-example-cred-"), name)
		assertValid(t, name)
		assert.NotEqual(t, "copy-example-cred", name, "must not collide with the name without dots")
		assert.NotEqual(t, name, SafeAccessCredentialSecretName("copy-example.cred"))
	})

	t.Run("no separator left before the hash", func(t *testing.T) {
		name := SafeAccessCredentialSecretName(strings.Repeat("a", 39) + "-.bbbbbbbbbbbbbbbbbbbb")
		assert.True(t, strings.HasPrefix(name, strings.Repeat("a", 39)+"-"), name)
		assert.NotContains(t, name, "--")
		assertValid(t, name)
	})

	t.Run("shortened name doesn't collide with a short name ending in its old 5-character hash", func(t *testing.T) {
		// From review: with a 5-character hash, these two produced the same name.
		target := strings.Repeat("a", 45)
		assert.NotEqual(t,
			SafeAccessCredentialSecretName(target+"-cred-787"),
			SafeAccessCredentialSecretName(target+"-15464"))
	})
}
