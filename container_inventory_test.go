package main

import (
	"reflect"
	"sync"
	"testing"

	"github.com/docker/docker/api/types"
)

func TestContainerInventoryNames(t *testing.T) {
	tests := []struct {
		name string
		in   []types.Container
		want []string
	}{
		{"empty", nil, []string{}},
		{"canonical, sorted, deduped", []types.Container{
			{Names: []string{"/photon-green"}, State: "running"},
			{Names: []string{"/geo-api-1"}, State: "exited"},
			{Names: []string{"/geo-api-1-lattice-updating"}, State: "running"},
			{Names: []string{"/web-retired-1734840000"}, State: "running"},
			// A recreate's temp name before the rename (APL-963).
			{Names: []string{"/photon-blue-ltcf6mxqa"}, State: "created"},
		}, []string{"geo-api-1", "photon-blue", "photon-green", "web"}},
		{"skips nameless", []types.Container{{Names: []string{"/"}}, {Names: nil}}, []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := containerInventoryNames(tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBusyTracker(t *testing.T) {
	b := &busyTracker{n: map[string]int{}}
	done1 := b.mark("geo-api-1")
	done2 := b.mark("geo-api-1-ltcf6mxqa") // same container, canonical
	if got := b.names(); !reflect.DeepEqual(got, []string{"geo-api-1"}) {
		t.Fatalf("names = %v", got)
	}
	done1()
	if got := b.names(); len(got) != 1 {
		t.Fatalf("cleared too early: %v", got)
	}
	done2()
	if got := b.names(); len(got) != 0 {
		t.Fatalf("not cleared: %v", got)
	}
}

func TestDeployingStackNames(t *testing.T) {
	var mu sync.RWMutex
	states := map[int]*deploymentRunState{
		1: {StackName: "geo", InProgress: true},
		2: {StackName: "geo", InProgress: true},
		3: {StackName: "web", InProgress: false},
	}
	if got := deployingStackNames(&mu, states); !reflect.DeepEqual(got, []string{"geo"}) {
		t.Fatalf("got %v", got)
	}
}
