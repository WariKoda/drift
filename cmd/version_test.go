package cmd

import (
	"bytes"
	"testing"
)

func TestVersionFlagsPrintWhatTheVersionCommandPrints(t *testing.T) {
	want := "drift " + resolvedVersion() + "\n"

	for _, arg := range []string{"version", "--version", "-v"} {
		t.Run(arg, func(t *testing.T) {
			var out bytes.Buffer
			rootCmd.SetOut(&out)
			rootCmd.SetArgs([]string{arg})
			t.Cleanup(func() {
				rootCmd.SetOut(nil)
				rootCmd.SetArgs(nil)
				if flag := rootCmd.Flags().Lookup("version"); flag != nil {
					_ = flag.Value.Set("false")
					flag.Changed = false
				}
			})

			if err := rootCmd.Execute(); err != nil {
				t.Fatalf("drift %s: %v", arg, err)
			}
			if got := out.String(); got != want {
				t.Errorf("drift %s printed %q, want %q", arg, got, want)
			}
		})
	}
}
