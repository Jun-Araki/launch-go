#!/bin/bash
{{ shellDefaults }}

echo "Configure firewall with SSH port, HTTP and HTTPS"

{{ if .Invalid -}}
echo "Invalid management SSH access policy or conflicting SSH port" >&2
exit 1
{{ else if .Restricted -}}
# AWS provisions as a sudo-capable user. Keep the watchdog, snapshots and
# confirmation entirely within a root-owned directory.
sudo -n bash -eu <<'LAUNCH_CONFIGURE_SSH'
umask 077
base=/var/lib/launchctl/ssh-firewall
install -d -m 0700 "$base"
guard="$base/$(tr -d '-' </proc/sys/kernel/random/uuid)"
mkdir -m 0700 "$guard"
cat > "$guard/policy.py" <<'LAUNCH_SSH_POLICY'
{{ .Helper }}
LAUNCH_SSH_POLICY
exec /usr/bin/python3 -I "$guard/policy.py" apply {{ .SSHPort }}{{ range .Sources }} {{ . }}{{ end }}
LAUNCH_CONFIGURE_SSH
{{ else -}}
sudo ufw allow {{ .SSHPort }}
sudo ufw allow 80
sudo ufw allow 443
sudo ufw --force enable
sudo service ufw restart
{{ end -}}
