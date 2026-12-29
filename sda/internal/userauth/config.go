package userauth

import (
	"strings"

	"github.com/neicnordic/sensitive-data-archive/internal/config/v2"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

var (
	allowedAudiences []string
)

func init() {
	config.RegisterFlags(
		&config.Flag{
			Name: "auth.allowed_audiences",
			RegisterFunc: func(flagSet *pflag.FlagSet, flagName string) {
				flagSet.StringSlice(flagName, nil, "Comma-separated list of accepted JWT audiences (aud claim); a token must contain at least one of them")
			},
			Required: true,
			AssignFunc: func(flagName string) {
				raw := viper.GetStringSlice(flagName)

				// Env vars arrive as a single string, so also split on commas.
				allowedAudiences = allowedAudiences[:0]
				for _, entry := range raw {
					for _, aud := range strings.Split(entry, ",") {
						if aud = strings.TrimSpace(aud); aud != "" {
							allowedAudiences = append(allowedAudiences, aud)
						}
					}
				}
			},
		},
	)
}
