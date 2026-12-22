package main

import (
	"testing"

	"github.com/pkg/sftp"
)

func TestValidArchiveSize(t *testing.T) {
	for _, test := range []struct {
		name  string
		attrs *sftp.FileStat
		valid bool
	}{
		{name: "empty archive", attrs: &sftp.FileStat{}, valid: true},
		{name: "at limit", attrs: &sftp.FileStat{Size: maxArchiveBytes}, valid: true},
		{name: "over limit", attrs: &sftp.FileStat{Size: maxArchiveBytes + 1}},
		{name: "missing attributes"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := validArchiveSize(test.attrs); got != test.valid {
				t.Errorf("validArchiveSize() = %t, want %t", got, test.valid)
			}
		})
	}
}
