package routing

import (
	"reflect"
	"testing"
)

type recordingIPSetExecutor struct {
	name string
	args []string
}

func (e *recordingIPSetExecutor) Run(name string, args ...string) error {
	e.name = name
	e.args = append([]string(nil), args...)
	return nil
}

func (e *recordingIPSetExecutor) Output(string, ...string) ([]byte, error) {
	return nil, nil
}

func TestIPSetManagerAddIPPermanent(t *testing.T) {
	exec := &recordingIPSetExecutor{}
	if err := NewIPSetManager(exec).AddIP("svpn_guest_r1xs4", "10.4.0.0/22", 0); err != nil {
		t.Fatal(err)
	}
	want := []string{"add", "svpn_guest_r1xs4", "10.4.0.0/22", "timeout", "0", "-exist"}
	if exec.name != "ipset" || !reflect.DeepEqual(exec.args, want) {
		t.Fatalf("got %s %v, want ipset %v", exec.name, exec.args, want)
	}
}
