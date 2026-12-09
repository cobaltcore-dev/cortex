// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package multicluster

import (
	"strings"
	"testing"
)

// allObjects is a resolveGVK func that treats every GVK as a registered object
// kind, so tests can focus on the routing/hierarchy logic rather than scheme
// registration.
func allObjects(string) (isList, ok bool) { return false, true }

func TestValidateOwnerHierarchies(t *testing.T) {
	remoteA := RemoteConfig{Host: "https://a:6443", Labels: map[string]string{"availabilityZone": "az-a"}}
	remoteB := RemoteConfig{Host: "https://b:6443", Labels: map[string]string{"availabilityZone": "az-b"}}

	const (
		res   = "cortex.cloud/v1alpha1/Reservation"
		cr    = "cortex.cloud/v1alpha1/CommittedResource"
		vm    = "cobaltcore.cloud/v1alpha1/VirtualMachine"
		hv    = "kvm.cloud.sap/v1/Hypervisor"
		resLs = "cortex.cloud/v1alpha1/ReservationList"
		migLs = "cortex.cloud/v1alpha1/MigrationList"
	)

	tests := []struct {
		name       string
		conf       ClientConfig
		resolveGVK func(string) (isList, ok bool)
		wantErr    string // substring; empty means no error expected
	}{
		{
			name: "valid home only",
			conf: ClientConfig{
				APIServers:       APIServersConfig{Home: HomeConfig{GVKs: []string{res, cr}}},
				OwnerHierarchies: []OwnerHierarchy{{GVK: res, OwnedBy: []string{cr}}},
			},
		},
		{
			name: "valid paired remotes",
			conf: ClientConfig{
				APIServers: APIServersConfig{Remotes: []RemoteConfig{
					withGVKs(remoteA, res, cr),
					withGVKs(remoteB, res, cr),
				}},
				OwnerHierarchies: []OwnerHierarchy{{GVK: res, OwnedBy: []string{cr}}},
			},
		},
		{
			name: "valid home plus remote fallback",
			conf: ClientConfig{
				APIServers: APIServersConfig{
					Home:    HomeConfig{GVKs: []string{res, cr}},
					Remotes: []RemoteConfig{withGVKs(remoteA, res, cr)},
				},
				OwnerHierarchies: []OwnerHierarchy{{GVK: res, OwnedBy: []string{cr}}},
			},
		},
		{
			name: "dependent home but owner remote",
			conf: ClientConfig{
				APIServers: APIServersConfig{
					Home:    HomeConfig{GVKs: []string{res}},
					Remotes: []RemoteConfig{withGVKs(remoteA, cr)},
				},
				OwnerHierarchies: []OwnerHierarchy{{GVK: res, OwnedBy: []string{cr}}},
			},
			wantErr: "must reside in the same cluster",
		},
		{
			name: "owner routed to a different remote set",
			conf: ClientConfig{
				APIServers: APIServersConfig{Remotes: []RemoteConfig{
					withGVKs(remoteA, res, cr),
					withGVKs(remoteB, res), // cr missing in az-b
				}},
				OwnerHierarchies: []OwnerHierarchy{{GVK: res, OwnedBy: []string{cr}}},
			},
			wantErr: "must reside in the same cluster",
		},
		{
			name: "multiple owners one conflicting",
			conf: ClientConfig{
				APIServers: APIServersConfig{
					Home:    HomeConfig{GVKs: []string{res, cr}},
					Remotes: []RemoteConfig{withGVKs(remoteA, vm)},
				},
				OwnerHierarchies: []OwnerHierarchy{{GVK: res, OwnedBy: []string{cr, vm}}},
			},
			wantErr: "owner " + vm,
		},
		{
			name: "dependent not configured",
			conf: ClientConfig{
				APIServers:       APIServersConfig{Home: HomeConfig{GVKs: []string{cr}}},
				OwnerHierarchies: []OwnerHierarchy{{GVK: res, OwnedBy: []string{cr}}},
			},
			wantErr: "not configured in home or any remote",
		},
		{
			name: "owner not configured",
			conf: ClientConfig{
				APIServers:       APIServersConfig{Home: HomeConfig{GVKs: []string{res}}},
				OwnerHierarchies: []OwnerHierarchy{{GVK: res, OwnedBy: []string{cr}}},
			},
			wantErr: "not configured in home or any remote",
		},
		{
			name: "empty gvk",
			conf: ClientConfig{
				OwnerHierarchies: []OwnerHierarchy{{GVK: "", OwnedBy: []string{cr}}},
			},
			wantErr: "empty gvk",
		},
		{
			name: "empty ownedBy",
			conf: ClientConfig{
				APIServers:       APIServersConfig{Home: HomeConfig{GVKs: []string{res}}},
				OwnerHierarchies: []OwnerHierarchy{{GVK: res, OwnedBy: nil}},
			},
			wantErr: "no ownedBy entries",
		},
		{
			name: "self reference",
			conf: ClientConfig{
				APIServers:       APIServersConfig{Home: HomeConfig{GVKs: []string{res}}},
				OwnerHierarchies: []OwnerHierarchy{{GVK: res, OwnedBy: []string{res}}},
			},
			wantErr: "cannot list itself",
		},
		{
			name: "duplicate dependent",
			conf: ClientConfig{
				APIServers: APIServersConfig{Home: HomeConfig{GVKs: []string{res, cr}}},
				OwnerHierarchies: []OwnerHierarchy{
					{GVK: res, OwnedBy: []string{cr}},
					{GVK: res, OwnedBy: []string{cr}},
				},
			},
			wantErr: "declared more than once",
		},
		{
			name: "duplicate owner",
			conf: ClientConfig{
				APIServers:       APIServersConfig{Home: HomeConfig{GVKs: []string{res, cr}}},
				OwnerHierarchies: []OwnerHierarchy{{GVK: res, OwnedBy: []string{cr, cr}}},
			},
			wantErr: "more than once",
		},
		{
			name: "list kind dependent rejected",
			conf: ClientConfig{
				APIServers:       APIServersConfig{Home: HomeConfig{GVKs: []string{resLs, cr}}},
				OwnerHierarchies: []OwnerHierarchy{{GVK: resLs, OwnedBy: []string{cr}}},
			},
			resolveGVK: func(s string) (isList, ok bool) { return s == resLs, true },
			wantErr:    "must be an object kind",
		},
		{
			name: "object kind with list suffix accepted",
			conf: ClientConfig{
				APIServers:       APIServersConfig{Home: HomeConfig{GVKs: []string{migLs, cr}}},
				OwnerHierarchies: []OwnerHierarchy{{GVK: migLs, OwnedBy: []string{cr}}},
			},
		},
		{
			name: "list companion routing mismatch",
			conf: ClientConfig{
				APIServers: APIServersConfig{
					// Object pair is home, but ReservationList leaks onto a remote.
					Home:    HomeConfig{GVKs: []string{res, cr}},
					Remotes: []RemoteConfig{withGVKs(remoteA, resLs)},
				},
				OwnerHierarchies: []OwnerHierarchy{{GVK: res, OwnedBy: []string{cr}}},
			},
			wantErr: "must route to the same cluster",
		},
		{
			name: "unknown dependent gvk",
			conf: ClientConfig{
				APIServers:       APIServersConfig{Home: HomeConfig{GVKs: []string{res, cr}}},
				OwnerHierarchies: []OwnerHierarchy{{GVK: res, OwnedBy: []string{cr}}},
			},
			resolveGVK: func(s string) (isList, ok bool) { return false, s != res },
			wantErr:    "not registered in the home scheme",
		},
		{
			name: "no hierarchies is valid",
			conf: ClientConfig{APIServers: APIServersConfig{Home: HomeConfig{GVKs: []string{res}}}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolve := tt.resolveGVK
			if resolve == nil {
				resolve = allObjects
			}
			err := validateOwnerHierarchies(tt.conf, resolve)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tt.wantErr, err.Error())
			}
		})
	}
}

// withGVKs returns a copy of r serving the given GVKs, so a single RemoteConfig
// template can be reused across cases with different served kinds.
func withGVKs(r RemoteConfig, gvks ...string) RemoteConfig {
	r.GVKs = gvks
	return r
}
