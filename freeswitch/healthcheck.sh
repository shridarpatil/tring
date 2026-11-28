#!/bin/sh
# Docker HEALTHCHECK for the Tring FreeSWITCH image (replaces the base image's
# /healthcheck.sh). The stock script ran fs_cli with FreeSWITCH's default ESL
# password, which Tring replaces with TRING_ESL_PASSWORD (vars.xml), so every
# check failed and the container always showed "unhealthy". Same fallback as
# vars.xml when the variable is unset.
fs_cli -p "${TRING_ESL_PASSWORD:-ClueCon}" -x status | grep -q '^UP'
