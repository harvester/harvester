package setting

import (
	"testing"

	lhv1beta2 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	longhorn "github.com/longhorn/longhorn-manager/types"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

func TestHandler_syncLonghornV2InterruptMode(t *testing.T) {
	tests := []struct {
		name         string
		settingValue string
		lhValue      string
		expectedLH   string
		expectErr    bool
	}{
		{
			name:         "empty value pushes the Harvester default (true) over the Longhorn default",
			settingValue: "",
			lhValue:      `{"v2":"false"}`,
			expectedLH:   `{"v2":"true"}`,
		},
		{
			name:         "explicit false disables interrupt mode",
			settingValue: "false",
			lhValue:      `{"v2":"true"}`,
			expectedLH:   `{"v2":"false"}`,
		},
		{
			name:         "explicit true enables interrupt mode",
			settingValue: "true",
			lhValue:      `{"v2":"false"}`,
			expectedLH:   `{"v2":"true"}`,
		},
		{
			name:         "no update when Longhorn already matches",
			settingValue: "true",
			lhValue:      `{"v2":"true"}`,
			expectedLH:   `{"v2":"true"}`,
		},
		{
			name:         "invalid value is rejected and Longhorn is untouched",
			settingValue: "yes",
			lhValue:      `{"v2":"false"}`,
			expectedLH:   `{"v2":"false"}`,
			expectErr:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset()
			handler := &Handler{
				longhornSettings:     fakeclients.LonghornSettingClient(clientset.LonghornV1beta2().Settings),
				longhornSettingCache: fakeclients.LonghornSettingCache(clientset.LonghornV1beta2().Settings),
			}

			assert.NoError(t, clientset.Tracker().Add(&lhv1beta2.Setting{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: util.LonghornSystemNamespaceName,
					Name:      string(longhorn.SettingNameDataEngineInterruptModeEnabled),
				},
				Value: tc.lhValue,
			}))

			err := handler.syncLonghornV2InterruptMode(&harvesterv1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.LonghornV2DataEngineInterruptModeSettingName},
				Default:    "true",
				Value:      tc.settingValue,
			})
			if tc.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			lhSetting, err := handler.longhornSettings.Get(util.LonghornSystemNamespaceName, string(longhorn.SettingNameDataEngineInterruptModeEnabled), metav1.GetOptions{})
			assert.NoError(t, err)
			assert.Equal(t, tc.expectedLH, lhSetting.Value)
		})
	}
}
