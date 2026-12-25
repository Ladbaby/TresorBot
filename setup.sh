#!/usr/bin/env bash
# Install Sun, Earth, or both from a TresorBot GitHub release.
# curl -fsSL https://raw.githubusercontent.com/Ladbaby/TresorBot/main/setup.sh | bash -s -- earth
set -euo pipefail

usage() {
    printf '%s\n' 'Usage: setup.sh [sun|earth|both] [--prerelease] [--adapters <list>]' \
        'Installs to ~/.local/bin; preserves ~/.config/tresorbot/*.yaml.' \
        'Without a role, asks which component to install when a terminal is available.' \
        'Set TRESORBOT_VERSION=v0.1.0 to pin a release.' \
        'Set TRESORBOT_PRERELEASE=true to include pre-releases.' \
        'Set TRESORBOT_NONINTERACTIVE=true to skip every prompt.' \
        '--adapters picks Earth agent adapters without prompting: names, numbers, "all" or "none".'
}
fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }
lower() { printf '%s' "$1" | tr '[:upper:]' '[:lower:]'; }

role=''
prerelease=${TRESORBOT_PRERELEASE:-false}
adapters_given=0
adapters_arg=''
while [[ $# -gt 0 ]]; do
    case "$1" in
        sun|earth|both) [[ -z "$role" ]] || fail 'Choose only one role.'; role=$1 ;;
        --prerelease) prerelease=true ;;
        --adapters)
            [[ $# -ge 2 ]] || fail '--adapters requires a value.'
            adapters_arg=$2
            adapters_given=1
            shift
            ;;
        --adapters=*) adapters_arg=${1#--adapters=}; adapters_given=1 ;;
        --help|-h) usage; exit 0 ;;
        *) fail "Unknown argument: $1" ;;
    esac
    shift
done
case "$(uname -s)" in
    Linux) platform=linux ;;
    Darwin) platform=darwin ;;
    *) fail 'This script supports Linux and macOS. On Windows use setup.ps1.' ;;
esac
case "$(uname -m)" in
    x86_64|amd64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) fail 'Supported architectures: amd64 and arm64.' ;;
esac
command -v gzip >/dev/null || fail 'gzip is required.'
if command -v curl >/dev/null; then
    download() { curl -fsSL --retry 2 -o "$2" "$1"; }
elif command -v wget >/dev/null; then
    download() { wget -q -O "$2" "$1"; }
else
    fail 'curl or wget is required.'
fi
if command -v sha256sum >/dev/null; then
    hash() { sha256sum "$1"; }
elif command -v shasum >/dev/null; then
    hash() { shasum -a 256 "$1"; }
else
    fail 'sha256sum or shasum is required for download verification.'
fi
repo=https://github.com/Ladbaby/TresorBot
api=https://api.github.com/repos/Ladbaby/TresorBot
agents_repo=https://github.com/Ladbaby/TresorBot-agents
agents_api=https://api.github.com/repos/Ladbaby/TresorBot-agents
bin_dir=$HOME/.local/bin
config_dir=$HOME/.config/tresorbot
tag_pattern='"tag_name"[[:space:]]*:[[:space:]]*"([^"]+)"'
work=$(mktemp -d "${TMPDIR:-/tmp}/tresorbot-setup.XXXXXX")
trap 'rm -rf "$work"' EXIT

# ── Interaction ────────────────────────────────────────────────────────
# `curl ... | bash` feeds the script on stdin, so prompts read the
# controlling terminal instead. Without one (CI, redirected runs) the script
# stops asking and keeps its old one-shot behaviour.
interactive=0
case "$(lower "${TRESORBOT_NONINTERACTIVE:-false}")" in
    1|true|yes) interactive=0 ;;
    *) if [[ -r /dev/tty && -w /dev/tty ]] && { true </dev/tty >/dev/tty; } 2>/dev/null; then interactive=1; fi ;;
esac
ask() {
    local question=$1 default=${2:-} reply=''
    if [[ -n "$default" ]]; then
        printf '%s [%s]: ' "$question" "$default" >&2
    else
        printf '%s: ' "$question" >&2
    fi
    IFS= read -r reply </dev/tty || reply=''
    [[ -n "$reply" ]] || reply=$default
    printf '%s' "${reply%$'\r'}"
}
if [[ -z "$role" ]]; then
    if [[ "$interactive" != 1 ]]; then
        usage >&2
        exit 1
    fi
    while :; do
        printf '\nWhat should this machine run?\n  1) Sun   - keeps your bots, memory and dashboard\n  2) Earth - runs bots on this machine\n  3) Both  - both on this machine\n' >&2
        reply=$(ask 'Choice (1-3)')
        case "$(lower "$reply")" in
            1|sun) role=sun; break ;;
            2|earth) role=earth; break ;;
            3|both) role=both; break ;;
            *) printf 'Enter 1, 2 or 3.\n' >&2 ;;
        esac
    done
    unset reply
fi
if [[ "$adapters_given" == 1 && "$role" == sun ]]; then
    fail '--adapters only applies to an Earth install.'
fi

version=${TRESORBOT_VERSION:-}
if [[ -z "$version" ]]; then
    endpoint=$api/releases/latest
    [[ "$prerelease" != true ]] || endpoint=$api/releases
    download "$endpoint" "$work/release.json" || fail 'Cannot fetch release information.'
    # Like Tresor's installer, use the first tag from GitHub's release response.
    # Public release discovery excludes drafts; /releases also includes prereleases.
    release_info=$(< "$work/release.json")
    [[ "$release_info" =~ $tag_pattern ]] || fail 'Cannot determine release version.'
    version=${BASH_REMATCH[1]}
fi
[[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z]+([.-][0-9A-Za-z]+)*)?$ ]] || fail 'Invalid release version; use v0.1.0 or v0.1.0-rc.1.'
base=$repo/releases/download/$version
download "$base/checksums.txt" "$work/checksums.txt" || fail 'Cannot download required checksums.'
verify() {
    local name=$1 expected='' count=0 checksum filename actual ignored
    while read -r checksum filename ignored; do
        filename=${filename%$'\r'}
        filename=${filename#\*}
        if [[ "$filename" == "$name" || "$filename" == "./$name" ]]; then
            [[ -z "$ignored" ]] || fail "Invalid checksum entry for $name."
            expected=$checksum
            count=$((count + 1))
        fi
    done < "$work/checksums.txt"
    [[ "$count" == 1 && "$expected" =~ ^[0-9a-fA-F]{64}$ ]] || fail "Missing or ambiguous checksum for $name."
    read -r actual ignored < <(hash "$work/$name")
    actual=$(printf '%s' "$actual" | tr '[:upper:]' '[:lower:]')
    expected=$(printf '%s' "$expected" | tr '[:upper:]' '[:lower:]')
    [[ "$actual" == "$expected" ]] || fail "Checksum mismatch for $name."
}
roles=("$role")
[[ "$role" != both ]] || roles=(sun earth)
# Complete all downloads and validation before replacing any installed files.
for component in "${roles[@]}"; do
    name=tresorbot-$component-$platform-$arch-$version.gz
    printf 'Downloading %s\n' "$name"
    download "$base/$name" "$work/$name" || fail "Cannot download $name."
    verify "$name"
    gzip -dc "$work/$name" > "$work/tresorbot-$component" || fail "Cannot extract $name."
    [[ -s "$work/tresorbot-$component" ]] || fail "Empty binary: $name."
    if [[ ! -e "$config_dir/$component.yaml" ]]; then
        example=$component.example.yaml
        download "$base/$example" "$work/$example" || fail "Cannot download $example."
        verify "$example"
        [[ -s "$work/$example" ]] || fail "Empty example config: $example."
    fi
done
mkdir -p "$bin_dir" "$config_dir"
created_configs=''
for component in "${roles[@]}"; do
    target=$bin_dir/tresorbot-$component
    if [[ -e "$target" ]]; then
        cp "$target" "$target.bak"
        printf 'Backup: %s.bak\n' "$target"
    fi
    cp "$work/tresorbot-$component" "$target"
    chmod +x "$target"
    if [[ ! -e "$config_dir/$component.yaml" ]]; then
        cp "$work/$component.example.yaml" "$config_dir/$component.yaml"
        chmod 600 "$config_dir/$component.yaml"
        created_configs="${created_configs:+$created_configs }$component"
    fi
    printf 'Installed %s (%s)\nConfig: %s/%s.yaml (existing settings preserved)\n' "$target" "$version" "$config_dir" "$component"
done

# ── Admin password ─────────────────────────────────────────────────────
# The example configs ship a placeholder. Setting a real one here means the
# dashboard works on first start instead of asking the operator to edit YAML.
generate_password() {
    if command -v openssl >/dev/null 2>&1; then
        openssl rand -hex 16
    else
        od -An -tx1 -N16 /dev/urandom | tr -d ' \n'
    fi
}
set_admin_password() {
    local file=$1 password=$2 tmp
    tmp=$file.tmp.$$
    if ! TRESORBOT_ADMIN_PASSWORD=$password awk '
        BEGIN { value = ENVIRON["TRESORBOT_ADMIN_PASSWORD"]; gsub(/\047/, "\047\047", value) }
        /^admin_password:/ { if (!done) { print "admin_password: \047" value "\047"; done = 1 }; next }
        { print }
        END { if (!done) print "admin_password: \047" value "\047" }
    ' "$file" > "$tmp"; then
        rm -f "$tmp"
        return 1
    fi
    mv "$tmp" "$file"
    chmod 600 "$file"
}
if [[ -n "$created_configs" && "$interactive" == 1 ]]; then
    for component in $created_configs; do
        printf '\nSet the admin password for the %s dashboard.\n' "$component" >&2
        password=$(ask 'Admin password (leave empty to generate one)')
        if [[ -z "$password" ]]; then
            password=$(generate_password)
            printf 'Generated admin password: %s\n' "$password" >&2
            printf 'Note it down; it is stored in %s/%s.yaml too.\n' "$config_dir" "$component" >&2
        fi
        if set_admin_password "$config_dir/$component.yaml" "$password"; then
            printf 'Saved the admin password in %s/%s.yaml\n' "$config_dir" "$component"
        else
            printf 'Could not update %s/%s.yaml; edit admin_password by hand.\n' "$config_dir" "$component" >&2
        fi
    done
fi
for component in "${roles[@]}"; do
    if grep -Eq 'admin_password:[[:space:]]*"?((replace-with-your-owner-password)|(your-earth-admin-password))"?[[:space:]]*$' "$config_dir/$component.yaml" 2>/dev/null; then
        printf 'Note: %s/%s.yaml still has the example admin_password. Set it before starting %s.\n' "$config_dir" "$component" "$component"
    fi
done

# ── Earth agent adapters ───────────────────────────────────────────────
# Adapters come from the TresorBot-agents release, installed through the
# Earth binary so the bundle is checked against the published digest.
# Detecting a local agent is only a hint for the default answer: every
# published adapter stays selectable even when its agent is not installed.
agent_description() {
    case "$1" in
        pi) printf 'Pi Coding Agent' ;;
        claude-code) printf 'Claude Code' ;;
        codex) printf 'OpenAI Codex' ;;
        *) printf '%s' "$1" ;;
    esac
}
agent_hint() {
    local name=$1 found
    case "$name" in
        pi)
            found=$(command -v pi 2>/dev/null || true)
            [[ -n "$found" ]] && { printf 'pi found at %s' "$found"; return 0; }
            [[ -d "$HOME/.pi" ]] && { printf 'found %s' "$HOME/.pi"; return 0; }
            ;;
        claude-code)
            found=$(command -v claude 2>/dev/null || true)
            [[ -n "$found" ]] && { printf 'claude found at %s' "$found"; return 0; }
            [[ -d "$HOME/.claude" ]] && { printf 'found %s' "$HOME/.claude"; return 0; }
            ;;
        codex)
            found=$(command -v codex 2>/dev/null || true)
            [[ -n "$found" ]] && { printf 'codex found at %s' "$found"; return 0; }
            [[ -d "$HOME/.codex" ]] && { printf 'found %s' "$HOME/.codex"; return 0; }
            ;;
        *) return 1 ;;
    esac
    return 1
}
agent_names=()
agent_versions=()
agent_bundles=()
agent_digests=()
agents_tag=''
load_agent_catalogue() {
    local release_json=$work/agents-release.json release_info bundle digest label rest name version
    download "$agents_api/releases/latest" "$release_json" 2>/dev/null || return 1
    release_info=$(< "$release_json")
    [[ "$release_info" =~ $tag_pattern ]] || return 1
    agents_tag=${BASH_REMATCH[1]}
    [[ -n "$agents_tag" ]] || return 1
    download "$agents_repo/releases/download/$agents_tag/digests.txt" "$work/agent-digests.txt" 2>/dev/null || return 1
    while read -r bundle digest label rest; do
        [[ -n "${bundle:-}" && "$bundle" == *.json ]] || continue
        digest=${digest%$'\r'}
        label=${label%$'\r'}
        [[ "$digest" =~ ^[0-9a-fA-F]{64}$ ]] || continue
        name=${bundle%.json}
        version=''
        if [[ "$label" == *@* ]]; then
            name=${label%@*}
            version=${label#*@}
        fi
        [[ -n "$name" ]] || continue
        agent_names+=("$name")
        agent_versions+=("${version:-unknown}")
        agent_bundles+=("$bundle")
        agent_digests+=("$(lower "$digest")")
    done < "$work/agent-digests.txt"
    [[ ${#agent_names[@]} -gt 0 ]]
}
# Prints the chosen zero-based indices separated by spaces. Empty means "none".
# Returns 1 when a name or number matches nothing listed.
parse_adapter_selection() {
    local raw token idx found picked=''
    raw=$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]' | tr ',' ' ')
    set -- $raw
    if [[ $# -eq 0 || "$*" == none ]]; then
        return 0
    fi
    if [[ "$*" == all ]]; then
        for ((idx = 0; idx < ${#agent_names[@]}; idx++)); do picked="${picked:+$picked }$idx"; done
        printf '%s\n' "$picked"
        return 0
    fi
    for token in "$@"; do
        if [[ "$token" =~ ^[0-9]+$ ]]; then
            idx=$((token - 1))
            [[ $idx -ge 0 && $idx -lt ${#agent_names[@]} ]] || return 1
        else
            found=''
            for ((idx = 0; idx < ${#agent_names[@]}; idx++)); do
                if [[ "${agent_names[$idx]}" == "$token" ]]; then found=$idx; break; fi
            done
            [[ -n "$found" ]] || return 1
            idx=$found
        fi
        case " $picked " in
            *" $idx "*) ;;
            *) picked="${picked:+$picked }$idx" ;;
        esac
    done
    printf '%s\n' "$picked"
}
print_adapter_commands() {
    local idx
    for idx in "$@"; do
        printf '  "%s/tresorbot-earth" agent install "%s/releases/download/%s/%s" --sha256 %s\n' \
            "$bin_dir" "$agents_repo" "$agents_tag" "${agent_bundles[$idx]}" "${agent_digests[$idx]}"
    done
}
install_earth_adapters() {
    local reply picked='' idx name version description hint verdict default_selection=''
    local node_major='' missing='' installed='' failed='' url
    agent_host_ok=1
    if [[ "$adapters_given" == 1 && "$(lower "$adapters_arg")" == none ]]; then
        printf 'No agent adapters selected.\n'
        return 0
    fi
    if ! load_agent_catalogue; then
        printf 'Could not fetch the agent adapter catalogue from %s.\n' "$agents_repo" >&2
        printf 'Install an adapter later with:\n  "%s/tresorbot-earth" agent install <bundle-url> --sha256 <digest>\n' "$bin_dir" >&2
        agent_host_ok=0
        return 0
    fi
    printf '\nAvailable agent adapters (%s):\n' "$agents_tag" >&2
    for ((idx = 0; idx < ${#agent_names[@]}; idx++)); do
        name=${agent_names[$idx]}
        version=${agent_versions[$idx]}
        description=$(agent_description "$name")
        if hint=$(agent_hint "$name"); then
            verdict="detected: $hint"
            default_selection="${default_selection:+$default_selection }$((idx + 1))"
        else
            verdict='not detected, still installable'
        fi
        printf '  %d) %s %s - %s (%s)\n' "$((idx + 1))" "$name" "$version" "$description" "$verdict" >&2
    done
    if [[ "$adapters_given" == 1 ]]; then
        if ! picked=$(parse_adapter_selection "$adapters_arg"); then
            fail "Unknown adapter selection: $adapters_arg (use listed names, numbers, all or none)."
        fi
    elif [[ "$interactive" == 1 ]]; then
        while :; do
            reply=$(ask 'Install which adapters? Numbers or names separated by spaces, "all" or "none"' "${default_selection:-none}")
            if picked=$(parse_adapter_selection "$reply"); then break; fi
            printf 'Pick numbers from the list, adapter names, "all" or "none".\n' >&2
        done
    else
        printf '\nNo agent adapters were installed because no terminal was available to ask.\nInstall one when Node.js 20+ and npm are on PATH:\n' >&2
        for ((idx = 0; idx < ${#agent_names[@]}; idx++)); do print_adapter_commands "$idx" >&2; done
        agent_host_ok=0
        return 0
    fi
    [[ -n "$picked" ]] || { printf 'No agent adapters selected.\n'; return 0; }

    # Installing an adapter fetches its runtime dependency with npm, and the
    # adapter needs Node.js 20+ to run, so check first: a missing runtime
    # prints the exact commands to run later instead of leaving a half-
    # installed adapter behind.
    command -v node >/dev/null 2>&1 || missing='node'
    command -v npm >/dev/null 2>&1 || missing="${missing:+$missing and }npm"
    if command -v node >/dev/null 2>&1; then
        node_major=$(node --version 2>/dev/null | sed 's/^v//' | cut -d. -f1 || true)
        if [[ "$node_major" =~ ^[0-9]+$ && "$node_major" -lt 20 ]]; then
            printf 'Warning: Node.js %s is installed, but agent adapters need Node.js 20 or newer.\n' "$(node --version 2>/dev/null || true)" >&2
        fi
    fi
    if [[ -n "$missing" ]]; then
        printf '\nEarth runs its agent adapters on Node.js 20+, and npm is needed to install them, but %s was not found on PATH.\n' "$missing" >&2
        printf 'Install Node.js 20+, then run:\n' >&2
        # shellcheck disable=SC2046 # Word splitting is how indices are passed.
        print_adapter_commands $picked >&2
        agent_host_ok=0
        return 0
    fi
    for idx in $picked; do
        name=${agent_names[$idx]}
        url=$agents_repo/releases/download/$agents_tag/${agent_bundles[$idx]}
        printf '\nInstalling the %s adapter...\n' "$name"
        if "$bin_dir/tresorbot-earth" agent install "$url" --sha256 "${agent_digests[$idx]}"; then
            installed="${installed:+$installed }$name"
        else
            printf 'Could not install the %s adapter. Retry with:\n' "$name" >&2
            print_adapter_commands "$idx" >&2
            failed="${failed:+$failed }$name"
        fi
    done
    if [[ -n "$installed" ]]; then printf 'Installed agent adapters: %s\n' "$installed"; fi
    [[ -z "$failed" ]] || printf 'Some adapters failed to install: %s\n' "$failed" >&2
    return 0
}
agent_host_ok=1
if [[ "$role" != sun ]]; then
    install_earth_adapters
fi

# ── Next steps ─────────────────────────────────────────────────────────
if [[ ":$PATH:" != *":$bin_dir:"* ]]; then
    # shellcheck disable=SC2016 # Print a literal $PATH for the user's profile.
    printf '\nAdd this to your shell profile:\n  export PATH="%s:$PATH"\n' "$bin_dir"
fi
print_next_steps() {
    local step=0 component
    printf '\nEdit each config, then start the components you installed:\n'
    for component in "${roles[@]}"; do
        printf '  "%s/tresorbot-%s" --config "%s/%s.yaml"\n' "$bin_dir" "$component" "$config_dir" "$component"
    done
    printf '\nAfter starting, finish setup in the web dashboards:\n'
    if [[ " ${roles[*]} " == *" sun "* ]]; then
        step=$((step + 1))
        printf '  %d. Sun:   open http://127.0.0.1:11520 and use Settings -> Connect Tresor.\n' "$step"
    fi
    if [[ " ${roles[*]} " == *" earth "* ]]; then
        step=$((step + 1))
        printf '  %d. Earth: open http://127.0.0.1:11521 and use "Connect to Sun".\n' "$step"
    fi
    if [[ "$role" != sun && "$agent_host_ok" != 1 ]]; then
        step=$((step + 1))
        printf '  %d. Install an agent adapter on this Earth (the commands above) before a bot can run on it.\n' "$step"
    fi
    printf '\nNo services have been started.\nGetting started guide:\n  https://ladbaby.github.io/TresorBot-docs/docs/user/getting-started\n'
}
print_next_steps
