#!/bin/sh
set -u

here=$PWD
case $0 in
*/*) self=$0 ;;
*) self=$(command -v -- "$0" 2>/dev/null) || self=./$0 ;;
esac
cd "${self%/*}/../.." || exit 2
root=$PWD
tsv=scripts/prose/structures.tsv
[ -r "$tsv" ] || {
	printf '%s\n' "$tsv" >&2
	exit 2
}
rg --pcre2-version >/dev/null 2>&1 || {
	printf '%s\n' 'rg --pcre2' >&2
	exit 2
}

nl='
'
tab='	'

exclude='!.git/**
!.claude/**
!dev/**
!_work/**
!dist/**
!creds/**
!pkg/gen/**
!**/testdata/**
!**/node_modules/**
!/scripts/ib-tour/catalog/**
!LICENSE
!NOTICE
!Makefile
!go.mod
!go.sum
!*.lock
!package-lock.json'

rune='\x27(?:[^\x27\\\n]|\\(?:[0-7]{3}|x[0-9a-fA-F]{2}|u[0-9a-fA-F]{4}|U[0-9a-fA-F]{8}|.))\x27'
comment='(?(DEFINE)(?<ss>(?:(?<=//[ ])|(?<=[.!?:][ ]))(?=[A-Z]))(?<se>(?=[.!?]?\n(?![\t ]*+//[ ]?\S))|(?=[.!?][ ]))(?<te>(?=\n(?![\t ]*+//[ ]?\S)))(?<core>'
wrapped='(?:[ ]|\n[\t ]*+//[ ]?(?=\S))'

whole=1
dirs=
files=
for arg do
	whole=0
	case $arg in
	/*) path=$arg ;;
	*) path=$here/$arg ;;
	esac
	while :; do
		case $path in
		*/./*) path=${path%%/./*}/${path#*/./} ;;
		*/.) path=${path%/.} ;;
		*/) path=${path%/} ;;
		*) break ;;
		esac
	done
	case $path in
	"$root") dirs=$dirs.$nl ;;
	"$root"/*)
		path=${path#"$root"/}
		if [ -d "$path" ]; then
			dirs=$dirs$path$nl
		elif [ -f "$path" ]; then
			files=$files$path$nl
		else
			printf '%s\n' "$arg" >&2
			exit 2
		fi
		;;
	*)
		printf '%s\n' "$arg" >&2
		exit 2
		;;
	esac
done

scope() {
	kind=text
	case $1 in
	gostring)
		globs='*.go'
		gap='(?:[ ]|[ ]"[ ]\+\n[\t ]*+"|"[ ]\+\n[\t ]*+"[ ])'
		head='(?m)(?(DEFINE)(?<ss>(?:(?<=[^\\]")|(?<=[.!?:][ ])|(?<=\\n))(?=[A-Z]))(?<se>(?=[.!?]?"(?![ ]\+\n))|(?=[.!?](?:[ ]|\\n)))(?<te>(?="(?![ ]\+\n)))(?<core>'
		tail='))\G(?:[^"`\x27/]++|/(?![/*])|`[^`]*+`|'$rune'|/\*(?s:.*?)\*/|//[^\n]*+|"(?!(?:[^"\\\n]|\\.)*?(?&core))(?:[^"\\\n]|\\.)*+")*+"(?:[^"\\\n]|\\.)*?\K(?&core)(?:[^"\\\n]|\\.)*+"'
		;;
	goraw)
		globs='*.go'
		gap='(?:[ ]|\n[\t ]*+(?=[^\s`]))'
		head='(?m)(?(DEFINE)(?<ss>(?:(?<=`)|(?<=\n)|(?<=[.!?:][ ]))(?=[A-Z]))(?<se>(?=[.!?]?(?:`|\n\n))|(?=[.!?][ \n]))(?<te>(?=`|\n))(?<code>(?:[^"`\x27/]++|/(?![/*])|"(?:[^"\\\n]|\\.)*+"|'$rune'|/\*(?s:.*?)\*/|//[^\n]*+)*+)(?<core>'
		tail='))\G(?:(?=[\n`])[^`]*?\K(?&core)[^`\n]*+|(?:(?![\n`])|(?=[\n`])[^`]*+`)(?:(?&code)`(?![^`]*?(?&core))[^`]*+`)*+(?&code)`[^`]*?\K(?&core)[^`\n]*+)'
		;;
	gocomment)
		globs='*.go'
		gap=$wrapped
		head='(?m)'$comment
		tail='))\G(?:[^"`\x27/]++|/(?![/*])|"(?:[^"\\\n]|\\.)*+"|`[^`]*+`|'$rune'|/\*(?s:.*?)\*/|//(?![^\n]*?(?&core))[^\n]*+)*+//[^\n]*?\K(?&core)[^\n]*+'
		;;
	proto)
		globs='*.proto'
		gap=$wrapped
		head='(?m)'$comment
		tail='))^(?:[^"/\n]|"(?:[^"\\\n]|\\.)*+"|/(?!/))*?//[^\n]*?\K(?&core)[^\n]*+'
		;;
	doc)
		globs='*.md'
		gap='(?:[ ]|\n(?=[^\s#>|`-]))'
		head='(?m)(?(DEFINE)(?<ss>(?:(?<![\s\S])|(?<=\n)|(?<=[.!?:][ ])|(?<=>)|(?<=[-*#][ ]))(?=[A-Z]))(?<se>(?=[.!?]?(?:\n|<|\z))|(?=[.!?][ ]))(?<te>(?=\n|<|\z))(?<core>'
		tail='))\G(?:```[^\n]*+\n(?s:.*?)\n```[^\n]*+(?:\n|\z)|(?!```)(?![^\n]*?(?&core))[^\n]*+(?:\n|\z))*+(?!```)[^\n]*?\K(?&core)[^\n]*+'
		;;
	markup)
		globs='*.html
*.htm
*.xml
*.nuspec'
		gap='(?:[ ]|\n[\t ]*+(?=[^\s<]))'
		head='(?m)(?(DEFINE)(?<ss>(?:(?<=>)|(?<=")|(?<=\n)|(?<=\[)|(?<=[.!?:][ ])|(?<=[-*#][ ]))(?=[A-Z]))(?<se>(?=[.!?]?(?:<|"|\n|\]\]>))|(?=[.!?][ ]))(?<te>(?=<|"|\n|\]\]>))(?<core>'
		tail='))(?&core)(?![^<>"\n]*+(?:"[^<>"\n]*+"[^<>"\n]*+)*+>)[^<>\n]*+'
		;;
	locale)
		globs='/internal/languages/locales/**/*.yaml'
		gap='[ ]'
		head='(?m)(?(DEFINE)(?<ss>(?:(?<=^")|(?<=[.!?:][ ])|(?<=\x{27E9}[ ]))(?=[A-Z]))(?<se>(?=[.!?]?":)|(?=[.!?][ ]))(?<te>(?=":|[ ]\x{27E8}))(?<core>'
		tail='))^"(?:[^"\\\n]|\\.)*?\K(?&core)(?=(?:[^"\\\n]|\\.)*+":)[^\n]*+'
		;;
	data)
		globs='*.yaml
*.yml
*.json
*.jsonc
!/internal/languages/locales/**
!lock.json
!extras.json
!runtimes.json'
		gap='(?:[ ]|\n[\t ]++(?=[^\s#-]))'
		head='(?m)(?(DEFINE)(?<ss>(?:(?<=:[ ])|(?<=:[ ]["\x27])|(?<=[.!?][ ])|(?<=\n[ ]{2})|(?<=\n[ ]{4})|(?<=\n[ ]{6})|(?<=-[ ])|(?<=-[ ]["\x27]))(?=[A-Z]))(?<se>(?=[.!?]?["\x27]?,?[\t ]*+\n)|(?=[.!?][ ]))(?<te>(?=["\x27]?,?[\t ]*+\n))(?<core>'
		tail='))^(?![\t ]*+#)[^\n]*?\K(?&core)[^\n]*+'
		;;
	all)
		kind=plain
		globs=
		;;
	go)
		kind=plain
		globs='*.go'
		;;
	golex)
		kind=absent
		globs='*.go'
		;;
	hash)
		kind=plain
		globs='*.sh
*.bash
*.py
*.yml
*.yaml
*.nix
*.ps1
*.toml
*.repo
Dockerfile
.gitignore
.dockerignore
.gitattributes
/packaging/stamps/*
/scripts/ib-tour/terminal/*'
		;;
	slash)
		kind=plain
		globs='*.js
*.mjs
*.cjs
*.ts
*.jsonc
*.css
*.s'
		;;
	block)
		kind=plain
		globs='*.nix
*.ps1'
		;;
	batch)
		kind=plain
		globs='*.cmd
*.bat'
		;;
	python)
		kind=plain
		globs='*.py'
		;;
	xml)
		kind=plain
		globs='*.html
*.htm
*.xml
*.nuspec'
		;;
	script)
		kind=plain
		globs='*.sh
*.bash
*.py
*.ps1
*.nix
*.js
*.mjs
*.cjs
*.ts
Dockerfile
/.github/**/*.yml
/.github/**/*.yaml'
		;;
	*) return 1 ;;
	esac
}

spaced() {
	rest=$1
	out=
	while :; do
		case $rest in
		*' '*)
			out=$out${rest%% *}$2
			rest=${rest#* }
			;;
		*)
			out=$out$rest
			break
			;;
		esac
	done
}

scan() {
	name=$1
	pattern=$2
	kept=$IFS
	IFS=$nl
	set -f
	set --
	for glob in $globs $exclude; do
		set -- "$@" -g "$glob"
	done
	if [ "$whole" = 1 ]; then
		targets=.
	else
		targets=$dirs
		for file in $files; do
			case $file in
			*/*)
				listed=$(rg --files --hidden --max-depth 1 "$@" -- "${file%/*}")
				wanted=$file
				;;
			*)
				listed=$(rg --files --hidden --max-depth 1 "$@" -- .)
				wanted=./$file
				;;
			esac
			case $nl$listed$nl in
			*"$nl$wanted$nl"*) targets=$targets$file$nl ;;
			esac
		done
	fi
	found=
	if [ -n "$targets" ]; then
		if [ "$kind" = absent ]; then
			found=$(rg --pcre2 -U --files-without-match --sort path --color never --hidden "$@" -e "$pattern" -- $targets)
			[ $? -le 1 ] || failed=1
			[ -z "$found" ] || found=$(printf '%s\n' "$found" | rg -N --color never '$' -r ':1:')
		else
			found=$(rg --pcre2 -U -n --no-heading --sort path --color never --hidden "$@" -e "$pattern" -- $targets)
			[ $? -le 1 ] || failed=1
		fi
	fi
	set +f
	IFS=$kept
	if [ -n "$found" ]; then
		printf '%s\n' "$found" | rg -N --color never '^(?:\./)?' -r "$name$tab"
		lines=$(printf '%s\n' "$found" | wc -l)
		count=$((count + lines))
	fi
}

total=0
failed=0
summary=
while IFS=$tab read -r structure scopes core <&3; do
	[ -n "$structure" ] || continue
	[ -n "$core" ] || {
		printf '%s\n' "$structure" >&2
		exit 2
	}
	count=0
	while [ -n "$scopes" ]; do
		case $scopes in
		*,*)
			one=${scopes%%,*}
			scopes=${scopes#*,}
			;;
		*)
			one=$scopes
			scopes=
			;;
		esac
		scope "$one" || {
			printf '%s\n' "$one" >&2
			exit 2
		}
		if [ "$kind" = text ]; then
			spaced "$core" "$gap"
			scan "$structure" "$head$out$tail"
		else
			scan "$structure" "(?m)$core"
		fi
	done
	summary=$summary$structure$tab$count$nl
	total=$((total + count))
done 3<"$tsv"
printf '%s' "$summary"
[ "$failed" = 0 ] || exit 2
[ "$total" = 0 ] || exit 1
exit 0
