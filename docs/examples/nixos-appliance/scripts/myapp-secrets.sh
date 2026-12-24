#!/usr/bin/env bash

# Copies myapp's secret from the parameter store to the host before the
# switch, as a root-only file myapp reads with EnvironmentFile=. The switch
# restarts only units whose definition changed, so this restarts myapp itself
# when the file's content changed.
#
# kest runs it with KEST_HOST set to the target's host:. kest.user's sudo rule
# allows systemd-run, which runs the write as root. A transient unit's PATH on
# NixOS doesn't include the system's packages, so the unit is given them.
set -euo pipefail

aws ssm get-parameter --with-decryption --name /myapp/env \
  --query Parameter.Value --output text |
  ssh -o BatchMode=yes -- "$KEST_HOST" \
    sudo -n systemd-run --unit=myapp-secrets --collect --pipe --wait --quiet \
    --setenv=PATH=/run/current-system/sw/bin -- \
    /run/current-system/sw/bin/bash -euc '
      install -d -m 0700 /var/lib/myapp-secrets
      new=$(mktemp /var/lib/myapp-secrets/.env.XXXXXX)
      cat >"$new"
      if cmp -s "$new" /var/lib/myapp-secrets/env; then
        rm -f "$new"
      else
        mv "$new" /var/lib/myapp-secrets/env
        systemctl try-restart myapp.service
      fi
    '
