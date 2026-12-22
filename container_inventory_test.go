package main

import (
	"reflect"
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
		}, []string{"geo-api-1", "photon-green", "web"}},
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
