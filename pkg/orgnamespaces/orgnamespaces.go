// Package orgnamespaces names Agent Platform organization namespaces by their
// organization. agent-platform-operator creates each organization's
// namespace and its public namespace, and labels both with the organization's
// name; the public one also carries SpaceLabel. The directory reads those
// labels, never the namespace's name.
package orgnamespaces

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

const (
	// OrganizationLabel is on an organization namespace and on its public
	// namespace: the name of the organization.
	OrganizationLabel = "agent-platform.giantswarm.io/organization"
	// ParentLabel is on an organization namespace: the parent namespace its
	// AgentPlatformOrganization lives in.
	ParentLabel = "agent-platform.giantswarm.io/parent"
	// SpaceLabel, set to SpacePublic, is on an organization's public
	// namespace, where the organization shares agents with every person on
	// the installation. Only agent-platform-operator sets it.
	SpaceLabel = "agent-platform.giantswarm.io/space"
	// SpacePublic is the value of SpaceLabel on a public namespace.
	SpacePublic = "public"
)

// Directory watches the namespaces labelled OrganizationLabel with the
// gateway's ServiceAccount (list and watch on namespaces). It decides nothing
// about access: it only names a namespace a person's roster already lists.
type Directory struct {
	factory informers.SharedInformerFactory
	lister  corelisters.NamespaceLister
	synced  cache.InformerSynced
}

// New builds a Directory on client; Start begins the watch.
func New(client kubernetes.Interface) *Directory {
	factory := informers.NewSharedInformerFactoryWithOptions(client, 0,
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = OrganizationLabel }))
	namespaces := factory.Core().V1().Namespaces()
	return &Directory{factory: factory, lister: namespaces.Lister(), synced: namespaces.Informer().HasSynced}
}

// Start lists and watches the organization namespaces until ctx ends.
func (d *Directory) Start(ctx context.Context) {
	d.factory.Start(ctx.Done())
}

// WaitForSync waits for the first list; false when ctx ends first. The
// gateway does not wait: Organization answers ok false until then. It is for
// a caller that must, such as a test.
func (d *Directory) WaitForSync(ctx context.Context) bool {
	return cache.WaitForCacheSync(ctx.Done(), d.synced)
}

// Organization is the name of the organization whose namespace namespace is,
// its public namespace included, and its parent namespace (ParentLabel; empty
// when the label is missing). ok is false for a namespace without a non-empty
// OrganizationLabel, and for every namespace until the first list has
// completed.
func (d *Directory) Organization(namespace string) (name, parent string, ok bool) {
	if !d.synced() {
		return "", "", false
	}
	ns, err := d.lister.Get(namespace)
	if err != nil {
		return "", "", false
	}
	name = ns.Labels[OrganizationLabel]
	if name == "" {
		return "", "", false
	}
	return name, ns.Labels[ParentLabel], true
}

// Public is true when namespace is the public namespace of the organization
// Organization names: it carries SpaceLabel set to SpacePublic. It is false
// for every other namespace, and for every namespace until the first list has
// completed.
func (d *Directory) Public(namespace string) bool {
	if !d.synced() {
		return false
	}
	ns, err := d.lister.Get(namespace)
	if err != nil {
		return false
	}
	return ns.Labels[OrganizationLabel] != "" && ns.Labels[SpaceLabel] == SpacePublic
}

// Shared is true when more than one organization the directory knows is
// named name: organization namespaces labelled name with more than one parent.
// A public namespace is its organization's second namespace, not a second
// organization, so it is not counted. It is false for every name until the
// first list has completed.
func (d *Directory) Shared(name string) bool {
	if name == "" || !d.synced() {
		return false
	}
	namespaces, err := d.lister.List(labels.SelectorFromSet(labels.Set{OrganizationLabel: name}))
	if err != nil {
		return false
	}
	parents := map[string]bool{}
	for _, ns := range namespaces {
		if ns.Labels[SpaceLabel] == SpacePublic {
			continue
		}
		parents[ns.Labels[ParentLabel]] = true
	}
	return len(parents) > 1
}
