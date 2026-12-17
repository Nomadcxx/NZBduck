package main

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

func TestPublish(t *testing.T) {
	for _, scenario := range []string{"success", "second rename fails", "restart fails", "fresh fails"} {
		t.Run(scenario, func(t *testing.T) {
			dest := t.TempDir()
			stage, err := os.MkdirTemp(dest, "stage")
			if err != nil {
				t.Fatal(err)
			}
			fresh := scenario == "fresh fails"
			for i, name := range binaries {
				if !fresh {
					write(t, dest+"/"+name, "old")
				}
				if i == 0 || scenario != "second rename fails" {
					write(t, stage+"/"+name, "new")
				}
			}
			check := func(want string) {
				t.Helper()
				for _, name := range binaries {
					b, err := os.ReadFile(dest + "/" + name)
					if want == "" && errors.Is(err, os.ErrNotExist) {
						continue
					}
					if err != nil || string(b) != want {
						t.Fatalf("%s = %q %v", name, b, err)
					}
				}
			}
			recovered := false
			err = publish(stage, dest, func() error {
				check("new")
				if scenario != "success" {
					return errors.New("restart failure")
				}
				return nil
			}, func() error { recovered = true; return nil })
			if scenario == "success" {
				if err != nil {
					t.Fatal(err)
				}
				check("new")
			} else {
				if err == nil || recovered != (scenario != "second rename fails") {
					t.Fatal(err, recovered)
				}
				if fresh {
					check("")
				} else {
					check("old")
				}
			}
		})
	}
}

func TestLockContention(t *testing.T) {
	dir := t.TempDir()
	first, err := lockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err = lockDir(dir); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal(err)
	}
}
