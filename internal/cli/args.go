package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// guardSeparator prevents pflag from consuming the first literal -- as a
// missing flag value and interpreting guest arguments (including --help).
func guardSeparator(root *cobra.Command, args []string) error {
	dash := slices.Index(args, "--")
	if dash < 1 {
		return nil
	}
	cmd, prefix, err := root.Find(args[:dash])
	if err != nil {
		return err
	}
	cmd.InitDefaultHelpFlag()
	cmd.InheritedFlags() // Merge persistent flags into the selected command.
	for i := 0; i < len(prefix); i++ {
		if f := needsValue(cmd.Flags(), prefix[i]); f != nil {
			i++
			if i == len(prefix) {
				return fmt.Errorf("flag --%s requires a value before --; use --%s=-- for a literal separator value", f.Name, f.Name)
			}
		}
	}
	return nil
}

func needsValue(flags *pflag.FlagSet, arg string) *pflag.Flag {
	if name, ok := strings.CutPrefix(arg, "--"); ok {
		if f := flags.Lookup(name); f != nil && f.NoOptDefVal == "" {
			return f
		}
	} else if strings.HasPrefix(arg, "-") {
		// A value-taking shorthand consumes the rest of its token, if any.
		for i := 1; i < len(arg); i++ {
			f := flags.ShorthandLookup(arg[i : i+1])
			if f == nil {
				break
			}
			if f.NoOptDefVal == "" {
				if i == len(arg)-1 {
					return f
				}
				break
			}
		}
	}
	return nil
}
