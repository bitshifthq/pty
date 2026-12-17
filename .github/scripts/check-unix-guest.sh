#!/bin/sh
set -eu

GO_VERSION=$1 TARGET_OS=$2 TARGET_ARCH=$3
system=$4 release=$5 build=$6
export GO_VERSION TARGET_OS TARGET_ARCH

if [ "$TARGET_OS" = solaris ] || [ "$TARGET_OS" = illumos ]; then
    export PATH="/usr/xpg4/bin:$PATH"
fi

uname -a
case "$system" in
    alpine)
        cat /etc/alpine-release
        test "$(cat /etc/alpine-release)" = "$release"
        ;;
    amazon|ubuntu|openeuler)
        cat /etc/os-release
        . /etc/os-release
        case "$system" in
            amazon) test "$ID/$VERSION_ID" = "amzn/$release" ;;
            ubuntu) test "$ID/$VERSION_ID" = "ubuntu/$release" ;;
            openeuler)
                test "$ID" = openEuler
                case "$release" in
                    *-LTS-*) test "$VERSION" = "${release%%-*} (${release#*-})" ;;
                    *) test "$VERSION_ID" = "$release" ;;
                esac
                ;;
        esac
        ;;
    dragonflybsd)
        case "$(uname -v)" in
            "DragonFly v$release-RELEASE "*) ;;
            *) echo "Unexpected DragonFly release $(uname -v)" >&2; exit 1 ;;
        esac
        ;;
    solaris)
        head -n 4 /etc/release
        grep -F "Oracle Solaris $release X86" /etc/release
        # The CBE image identifies itself by the build in uname, not /etc/release.
        test "$(uname -v)" = "$build"
        ;;
    omnios)
        head -n 4 /etc/release
        grep -F "$release" /etc/release
        ;;
    *)
        case "$(uname -r)" in
            "$release"|"$release"-*) ;;
            *) echo "Unexpected $system release $(uname -r)" >&2; exit 1 ;;
        esac
        ;;
esac

gzip -dc go.tar.gz | tar -xf -
export PATH="$PWD/go/bin:$PATH"
cd source
sh .github/scripts/check-runtime.sh
