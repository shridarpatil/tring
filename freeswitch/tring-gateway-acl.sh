#!/bin/sh
# Emits <node> entries for acl.conf.xml's gateway lists ('domains' and
# 'tring_gateway', included via X-PRE-PROCESS cmd="exec") from
# TRING_GATEWAY_CIDRS: the private addresses your media gateways run on. The
# api reads the same variable: it sends a queued inbound call only to a
# gateway inside it.
#
#   TRING_GATEWAY_CIDRS=10.0.2.0/24
#   TRING_GATEWAY_CIDRS=10.0.2.0/24,10.0.3.0/24
#
# Give the subnet gateways start in, not their IPs: a new gateway gets a new
# IP but the subnet stays, so nothing here is reloaded when one starts. Keep
# that subnet for gateways only: anything in it may place calls over any
# tenant's trunk.
#
# Loopback and TRING_INTERNAL_IP are listed in acl.conf.xml itself, so a
# gateway on this box needs nothing here. Entries must be IPv4/IPv6 addresses
# or CIDRs; anything else, or a /0 (it would trust every source), is dropped
# and reported on stderr, so the variable can't inject XML or open the trunk
# to all.
set -f
for c in $(echo "$TRING_GATEWAY_CIDRS" | tr ',' ' '); do
    if ! echo "$c" | grep -Eq '^([0-9]{1,3}\.){3}[0-9]{1,3}(/[0-9]{1,2})?$|^[0-9A-Fa-f:]+(/[0-9]{1,3})?$'; then
        echo "tring-gateway-acl: ignoring invalid entry '$c'" >&2
        continue
    fi
    case "$c" in
    */0)
        echo "tring-gateway-acl: ignoring '$c': it would trust every source" >&2
        continue
        ;;
    */*) ;;
    *:*) c="$c/128" ;;
    *) c="$c/32" ;;
    esac
    echo "<node type=\"allow\" cidr=\"$c\"/>"
done
