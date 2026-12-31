# Declare a setting once

A single typed descriptor must govern defaults, flags, environment, TOML,
validation and log redaction. Separate lists let settings drift and secrets
slip into logs. Prefer compiler-checked accessors over reflection, tags or
generation. Keep an independent test of which settings may appear in logs.

File selection is bootstrap, not an ordinary setting. Help and version must
still work with broken configuration.
