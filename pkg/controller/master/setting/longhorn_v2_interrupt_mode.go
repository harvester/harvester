package setting

import (
	"fmt"

	lhtypes "github.com/longhorn/longhorn-manager/types"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/util"
)

func (h *Handler) syncLonghornV2InterruptMode(setting *harvesterv1.Setting) error {
	enabled := setting.Value
	if enabled == "" {
		enabled = setting.Default
	}
	if enabled != "true" && enabled != "false" {
		return fmt.Errorf("invalid value %q for setting %s, must be true or false", enabled, setting.Name)
	}
	lhValue := fmt.Sprintf(`{"v2":"%s"}`, enabled)

	lhSetting, err := h.longhornSettingCache.Get(util.LonghornSystemNamespaceName, string(lhtypes.SettingNameDataEngineInterruptModeEnabled))
	if err != nil {
		return err
	}
	if lhSetting.Value == lhValue {
		return nil
	}

	lhSettingCpy := lhSetting.DeepCopy()
	lhSettingCpy.Value = lhValue
	_, err = h.longhornSettings.Update(lhSettingCpy)
	return err
}
