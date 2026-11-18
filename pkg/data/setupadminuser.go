package data

import (
	"github.com/harvester/harvester/pkg/auth/pbkdf2"
	"github.com/harvester/harvester/pkg/config"
	"github.com/harvester/harvester/pkg/util"
	mgmtv3 "github.com/rancher/rancher/pkg/apis/management.cattle.io/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	defaultUserTriggerConfigMap = "admincreated"
	defaultInitPassword         = "admin"
)

func SetupAdminUser(mgmtCtx *config.Management) error {
	_, err := mgmtCtx.CoreFactory.Core().V1().ConfigMap().Get(util.CattleSystemNamespaceName, defaultUserTriggerConfigMap, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			// setup admin user and configmap
			return setup(mgmtCtx)
		}
		return err
	}
	return nil
}

// apply configmap and create admin user if needed
func setup(mgmtCtx *config.Management) error {
	user := &mgmtv3.User{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "user-",
			Labels: map[string]string{
				util.BootstrapUserLabelKey: util.BootstrapUserLabelValue,
			},
		},
		MustChangePassword: true,
		Username:           util.DefaultAdminUser,
		DisplayName:        "Default Admin",
	}
	userObj, err := mgmtCtx.RancherManagementFactory.Management().V3().User().Create(user)

	// create defaultTriggerConfigMap
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      defaultUserTriggerConfigMap,
			Namespace: util.CattleSystemNamespaceName,
		},
	}
	_, err = mgmtCtx.CoreFactory.Core().V1().ConfigMap().Create(cm)
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}

	// setup admin password
	newCredManager := pbkdf2.New(mgmtCtx.CoreFactory.Core().V1().Secret().Cache(), mgmtCtx.CoreFactory.Core().V1().Secret())
	return newCredManager.CreatePassword(userObj, defaultInitPassword)
}
