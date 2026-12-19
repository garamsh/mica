#!/usr/bin/env bash
# Resolves each name of HOSTS in the builder VM and fails at the first it cannot, naming it and the
# VM's resolvers. A build keeps only what a Feature wrote under /usr, /opt or /etc and refuses an
# empty one, so it writes the names it resolved under /usr/local, where the other Features install.
set -euo pipefail

hosts=${HOSTS:-deb.debian.org}
for host in $hosts; do
  timeout 30 getent ahosts "$host" >/dev/null || {
    echo "resolve-check: the builder VM cannot resolve $host with the resolvers $(awk '$1 == "nameserver" { printf "%s ", $2 }' /etc/resolv.conf)" >&2
    exit 1
  }
done
mkdir -p /usr/local/share/mvmd-resolve-check
echo "$hosts" >/usr/local/share/mvmd-resolve-check/hosts
# TEMPORARY diagnosis of the builder's snapshot (garamsh/mvmd#1264).
{
  echo "--- diag"; id; readlink /proc/1/root; cat /proc/self/mountinfo
  stat -c '%d %i %F %n' / /usr /usr/local /usr/local/share /usr/local/share/mvmd-resolve-check /usr/local/share/mvmd-resolve-check/hosts /etc /etc/passwd /tmp
  echo "find-all $(find / -xdev | wc -l) find-usr $(find / -xdev -path '/usr/*' | wc -l)"
  find / -xdev -newer /etc/passwd -path '/usr/*' | head
  find / -xdev -name hosts | head; ls -la /tmp/mvmd-plugin | head; find --version | head -1
} >&2
exit 1
