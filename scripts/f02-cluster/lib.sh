# shellcheck shell=bash
# Shared helpers for the F02 cluster scripts. Sourced, not executed.

# f02_inventory prints the host state that provisioning can change, in a
# stable order, so a pre-run and post-teardown snapshot can be diffed.
f02_inventory() {
  echo '## interfaces'; ls /sys/class/net
  echo '## mounts'; awk '{print $2}' /proc/mounts | sort -u
  echo '## iptables chains'; { iptables-save 2>/dev/null || true; } | awk '/^[:*]/ {print $1}' | sort -u
  echo '## ip6tables chains'; { ip6tables-save 2>/dev/null || true; } | awk '/^[:*]/ {print $1}' | sort -u
  echo '## nft tables'; { nft list tables 2>/dev/null || true; } | sort
  # iptables-nft hides the legacy x_tables backend. Empty legacy tables are
  # registered on first query and cannot be unloaded when ip_tables is built
  # in, so record them, and any legacy rules, separately.
  echo '## legacy iptables tables'; { cat /proc/net/ip_tables_names /proc/net/ip6_tables_names 2>/dev/null || true; } | sort
  echo '## legacy iptables rules'
  { iptables-legacy-save 2>/dev/null || true; ip6tables-legacy-save 2>/dev/null || true; } | grep -c '^-A' || true
}
