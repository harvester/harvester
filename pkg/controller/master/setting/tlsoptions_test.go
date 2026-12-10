package setting

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/harvester/harvester/pkg/settings"
)

func TestGenerateUnstructuredTLSOptionALPNProtocols(t *testing.T) {
	tests := []struct {
		name           string
		alpnProtocols  []string
		expectedExists bool
		expectedValue  []string
	}{
		{
			name:           "nil protocols omit the field",
			expectedExists: false,
		},
		{
			name:           "empty protocols omit the field",
			alpnProtocols:  []string{},
			expectedExists: false,
		},
		{
			name:           "configured protocols are retained",
			alpnProtocols:  []string{"h2", "http/1.1"},
			expectedExists: true,
			expectedValue:  []string{"h2", "http/1.1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tlsOption, err := generateUnstructuredTLSOption(&settings.TLSOptionSpec{
				ALPNProtocols: tt.alpnProtocols,
			})
			assert.NoError(t, err)

			protocols, found, err := unstructured.NestedStringSlice(tlsOption.Object, "spec", "alpnProtocols")
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedExists, found)
			assert.Equal(t, tt.expectedValue, protocols)
		})
	}
}
