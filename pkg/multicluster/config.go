// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package multicluster

type ClientConfig struct {
	// Apiserver configuration mapping GVKs to home or remote clusters.
	// Every GVK used through the multicluster client must be listed
	// in either Home or Remotes. Unknown GVKs will cause an error.
	APIServers APIServersConfig `json:"apiservers"`
	// OwnerHierarchies declares the owner-reference relationships between
	// resource kinds that the code relies on. Kubernetes garbage collection
	// requires an owner and its dependent to reside in the same cluster, so the
	// multicluster client validates at startup that every dependent and all of
	// its owners route to the same home/remote apiservers. These describe the
	// code's ownership contracts and are not tied to a specific apiserver
	// layout: they stay the same even when remotes are added, and only exist to
	// keep the apiservers routing honest.
	OwnerHierarchies []OwnerHierarchy `json:"ownerHierarchies,omitempty"`
}

// OwnerHierarchy declares that a dependent resource kind (GVK) is owned, via
// Kubernetes owner references, by one or more owner kinds (OwnedBy). Because
// cross-cluster owner references are not honoured by garbage collection, the
// dependent and every owner must route to exactly the same cluster(s). The
// multicluster client enforces this during InitFromConf.
type OwnerHierarchy struct {
	// GVK is the dependent resource kind, formatted as "<group>/<version>/<Kind>".
	GVK string `json:"gvk"`
	// OwnedBy lists the possible owner resource kinds, each formatted as
	// "<group>/<version>/<Kind>". The list enumerates owner kinds a dependent
	// may carry, not owners that must all be present simultaneously.
	OwnedBy []string `json:"ownedBy"`
}

// APIServersConfig separates resources into home and remote clusters.
type APIServersConfig struct {
	// Resources managed in the cluster where cortex is deployed.
	Home HomeConfig `json:"home"`
	// Resources managed in remote clusters.
	Remotes []RemoteConfig `json:"remotes,omitempty"`
}

// HomeConfig lists GVKs that are managed in the home cluster.
type HomeConfig struct {
	// The resource GVKs formatted as "<group>/<version>/<Kind>".
	GVKs []string `json:"gvks"`
}

// RemoteConfig maps multiple GVKs to a remote kubernetes apiserver with
// routing labels. It is assumed that the remote apiserver accepts the
// serviceaccount tokens issued by the local cluster.
type RemoteConfig struct {
	// The remote kubernetes apiserver url, e.g. "https://my-apiserver:6443".
	Host string `json:"host"`
	// The root CA certificate to verify the remote apiserver.
	// Ignored if InsecureSkipTLSVerify is true.
	CACert string `json:"caCert,omitempty"`
	// InsecureSkipTLSVerify disables verification of the remote apiserver's
	// TLS certificate. Use this for apiservers whose CA certificate rotates
	// frequently and does not chain to a stable root. Mutually exclusive
	// with CACert: when true, CACert is ignored.
	InsecureSkipTLSVerify bool `json:"insecureSkipTLSVerify,omitempty"`
	// The resource GVKs this apiserver serves, formatted as "<group>/<version>/<Kind>".
	GVKs []string `json:"gvks"`
	// Labels used by ResourceRouters to match resources to this cluster
	// for write operations (Create/Update/Delete/Patch).
	Labels map[string]string `json:"labels,omitempty"`
}
