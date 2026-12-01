#!/system/bin/sh
# liberar-ram — desafoga o aparelho sem matar o que importa.
#
# - `am kill-all` mata SÓ processos em background (cache do Android): apps
#   fechados, atividade antiga. Não toca em serviço em primeiro plano.
# - `drop_caches` joga fora o page cache (arquivos já lidos) — o kernel
#   recarrega do disco quando precisar.
# Nada aqui mexe no host OpenBot (ele roda no chroot, como processo do shell).
#
# Medido no rodin em 2026-11-30 21:49:
#   MemAvailable 4,19 GB -> 4,42 GB · MemFree 106 MB -> 2,85 GB
#   swap usado 4,86 GB -> 2,69 GB · zram 1,63 GB -> 1,04 GB · temp 39,2 -> 37,3 °C

avail() { awk '/^MemAvailable/{printf "%.2f GB", $2/1048576}' /proc/meminfo; }
swapu() { awk '/^SwapTotal/{t=$2} /^SwapFree/{f=$2} END{printf "%.2f GB", (t-f)/1048576}' /proc/meminfo; }

echo "antes:  disponível $(avail) · swap usado $(swapu)"
am kill-all 2>/dev/null
sleep 2
sync
echo 3 > /proc/sys/vm/drop_caches 2>/dev/null
sleep 1
echo "depois: disponível $(avail) · swap usado $(swapu)"
