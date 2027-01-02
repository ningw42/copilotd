# Let the CLI select a named timezone and the daemon own calendar membership

The CLI supplies a loadable IANA-style timezone name or `UTC`, never a numeric
offset. The daemon applies its own zone rules so calendar periods account for
DST and historical transitions. Embed timezone data as a fallback when host
data is unavailable, without overriding platform or operator-provided data.

When no timezone is configured, discover the CLI's local zone without silently
substituting UTC or the daemon's zone. On Unix, an explicitly empty `TZ` means
UTC; require explicit selection when local evidence is ambiguous, unverifiable
or depends on custom zone roots. On Windows, use the first CLDR candidate for
the native timezone key and home territory as a representative zone, not proof
of the user's city
([provenance](../../internal/usage/reportcli/windowszonesdata/PROVENANCE.md)).
Use the world default only when territory information or its mapping is
unavailable. Require explicit selection if dynamic timezone discovery fails,
dynamic DST is disabled, the key is unusable or the selected zone cannot be
loaded.

The daemon owns calendar bucket membership. Resolve each selected local date to
its earliest actual UTC occurrence and assign Turns by contiguous half-open UTC
intervals, even when a historical clock reversal moves the displayed date
backwards. Reject explicitly selected boundary dates that do not exist in the
zone, skip coincident internal bucket edges rather than inventing empty
periods, and bound TZif transition work against pathological zone data.
