#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"

system=$(nix eval --impure --raw --expr builtins.currentSystem)

fetches_of_pinned_packages() {
  nix eval --raw ".#packages.$system" --apply '
    ps: builtins.concatStringsSep "\n" (builtins.concatMap (name:
      let
        package = ps.${name};
        srcHash = builtins.tryEval (package.src.outputHash or null);
        fetches = builtins.filter (attr: package ? ${attr}) [ "src" "goModules" "cargoDeps" "npmDeps" "yarnOfflineCache" ];
      in if srcHash.success && srcHash.value != null
        then [ "${srcHash.value} ${builtins.concatStringsSep " " (map (attr: "${name}.${attr}") fetches)}" ]
        else [ ])
      (builtins.attrNames ps))' |
    while read -r src_hash fetches || [ -n "$src_hash" ]; do
      if grep -qF -- "$src_hash" ./*.nix; then
        for fetch in $fetches; do echo ".#packages.$system.$fetch"; done
      fi
    done
}

for round in 1 2 3 4 5; do
  fetches=$(fetches_of_pinned_packages)
  [ -n "$fetches" ] || { echo "no pinned fetches found" >&2; exit 1; }
  mapfile -t installables <<<"$fetches"
  if log=$(nix build --no-link --keep-going "${installables[@]}" 2>&1 &&
    nix build --no-link --keep-going --rebuild "${installables[@]}" 2>&1); then exit 0; fi

  replaced=false
  while read -r specified got; do
    if [ "$(grep -ohF -- "$specified" ./*.nix | wc -l)" -gt 1 ]; then
      echo "$specified is pinned more than once; give each fetch its own placeholder hash" >&2
      exit 1
    fi
    for file in $(grep -lF -- "$specified" ./*.nix); do
      sed -i "s|$specified|$got|" "$file"
      echo "$file: $specified -> $got"
      replaced=true
    done
  done < <(awk '/specified:/ { specified = $2 } /got:/ { print specified, $2 }' <<<"$log")

  if [ "$replaced" = false ]; then
    echo "$log" >&2
    exit 1
  fi
done
echo "hashes still changing after $round rounds" >&2
exit 1
