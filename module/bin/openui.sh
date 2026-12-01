#!/system/bin/sh
# Abre o painel do OpenBot na WebUI do KernelSU Next.
# A WebUIActivity exige as extras "id" e "name" — sem elas a activity se fecha na hora.
exec am start -n com.rifsxd.ksunext/com.rifsxd.ksunext.ui.webui.WebUIActivity \
  --es id OpenBot \
  --es name "OpenBot · Headless" \
  --ez is_internal_transition true \
  --activity-reorder-to-front
