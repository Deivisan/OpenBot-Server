#!/system/bin/sh
# action — botão "Ação" do KernelSU: diagnóstico completo do host headless.
MODDIR=${0%/*}
CTL="$MODDIR/bin/openbotctl"

exec sh "$CTL" diag
