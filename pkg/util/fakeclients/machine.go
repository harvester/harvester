package fakeclients

import (
	"context"

	clusterv1beta1 "github.com/harvester/harvester/pkg/generated/clientset/versioned/typed/cluster.x-k8s.io/v1beta1"
	"github.com/rancher/wrangler/v3/pkg/generic"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
)

type MachineClient func(string) clusterv1beta1.MachineInterface

func (c MachineClient) Update(machine *clusterv1.Machine) (*clusterv1.Machine, error) {
	return c(machine.Namespace).Update(context.TODO(), machine, metav1.UpdateOptions{})
}

func (c MachineClient) Get(namespace, name string, options metav1.GetOptions) (*clusterv1.Machine, error) {
	return c(namespace).Get(context.TODO(), name, options)
}

func (c MachineClient) Create(machine *clusterv1.Machine) (*clusterv1.Machine, error) {
	return c(machine.Namespace).Create(context.TODO(), machine, metav1.CreateOptions{})
}

func (c MachineClient) Delete(namespace, name string, options *metav1.DeleteOptions) error {
	return c(namespace).Delete(context.TODO(), name, *options)
}

func (c MachineClient) List(namespace string, options metav1.ListOptions) (*clusterv1.MachineList, error) {
	return c(namespace).List(context.TODO(), options)
}

func (c MachineClient) UpdateStatus(_ *clusterv1.Machine) (*clusterv1.Machine, error) {
	panic("implement me")
}

func (c MachineClient) Watch(_ string, _ metav1.ListOptions) (watch.Interface, error) {
	panic("implement me")
}

func (c MachineClient) Patch(_, _ string, _ types.PatchType, _ []byte, _ ...string) (*clusterv1.Machine, error) {
	panic("implement me")
}

func (c MachineClient) WithImpersonation(_ rest.ImpersonationConfig) (generic.ClientInterface[*clusterv1.Machine, *clusterv1.MachineList], error) {
	panic("implement me")
}

type MachineCache func(string) clusterv1beta1.MachineInterface

func (c MachineCache) Get(namespace, name string) (*clusterv1.Machine, error) {
	return c(namespace).Get(context.TODO(), name, metav1.GetOptions{})
}

func (c MachineCache) List(namespace string, selector labels.Selector) ([]*clusterv1.Machine, error) {
	list, err := c(namespace).List(context.TODO(), metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return nil, err
	}
	result := make([]*clusterv1.Machine, 0, len(list.Items))
	for i := range list.Items {
		result = append(result, &list.Items[i])
	}
	return result, err
}

func (c MachineCache) AddIndexer(_ string, _ generic.Indexer[*clusterv1.Machine]) {
	panic("implement me")
}

func (c MachineCache) GetByIndex(_, _ string) ([]*clusterv1.Machine, error) {
	panic("implement me")
}
