#!/bin/sh
# Shows an X2Go session on the client's monitor: the desktop runs there in
# nxagent, and nxproxy brings its picture here through SSH. The arguments are
# the ssh command with the computer at its end. COMMAND, QUOTED, GEOMETRY and LAYOUT
# come from the environment, and the agent reads the lines with "orch:".
ctl=$HOME/ctl

name=
new=

say() { echo "orch: $*"; }
leave() { drop; say "$@"; exit 1; }
# A program that goes on there must not hold the output, or ssh waits for it.
there() { ssh -F none -S "$ctl" -o ProxyCommand=false there "$1" 2>> "$HOME/there.log" 3>&-; }

# The connection ends with this script, however that ends, because it waits for
# the end of its input. It is in its own process group to be there for hush.
mkfifo "$HOME/life"
setsid "$@" -M -S "$ctl" 'cat > /dev/null' < "$HOME/life" &
link=$!
exec 3> "$HOME/life"
i=0
until [ -S "$ctl" ] && [ -e "$HOME/signed-in" ]; do
	kill -0 $link 2> /dev/null || { wait $link; exit 255; }
	i=$((i + 1)); [ $i -lt 150 ] || exit 255
	sleep 0.2
done
say "signed in"

there 'command -v x2gostartagent' > /dev/null || leave missing

# A session that nothing has connected to yet can't be continued later.
drop() {
	[ -z "$new" ] || there "timeout 3 x2goterminate-session $name" > /dev/null
	new=
}

# The programs there go on, so that the same person can continue later.
hush() {
	trap '' TERM
	if [ -n "$new" ]; then
		drop
	elif [ -n "$name" ]; then
		there "timeout 3 x2gosuspend-session $name" > /dev/null
	fi
	exit 0
}
trap hush TERM

# sessions lists those with the same command, whose name has no characters that
# a shell would notice: agent|name|display|host|state|began|cookie|...|port
mine=_stD$(printf %s "$COMMAND" | tr -cd 'A-Za-z0-9_.-')_
sessions() { there x2golistsessions | grep '^[0-9]*|[A-Za-z0-9_.-]*|[0-9]*|'; }
field() { printf %s "$line" | cut -d'|' -f"$1"; }

becomes() {
	i=0
	until [ "$(sessions | grep -F "|$name|" | cut -d'|' -f5)" = "$1" ]; do
		i=$((i + 1))
		[ $i -lt 8 ] || return 1
		sleep 1
	done
}

line=$(sessions | grep -F "$mine" | grep '|[RS]|' | tail -n 1)
name=$(field 2)
if [ "$(field 5)" = R ]; then
	# Another computer shows it, or it is a leftover of one that broke.
	there "timeout 10 x2gosuspend-session $name" > /dev/null
	becomes S || { there "timeout 10 x2goterminate-session $name" > /dev/null; name=; }
fi
if [ -n "$name" ]; then
	# This sets the keyboard at its end, for which it waits for nxproxy.
	there "setsid x2goresume-session $name $GEOMETRY lan 16m-jpeg-9 null 'pc105/$LAYOUT' 1 none > /dev/null 2>&1 &" > /dev/null
	becomes R || { there "timeout 10 x2goterminate-session $name" > /dev/null; name=; }
fi
if [ -z "$name" ]; then
	name=$(there "x2gostartagent $GEOMETRY lan 16m-jpeg-9 unix-kde-depth_24 null 'pc105/$LAYOUT' 1 D $QUOTED none" | sed -n 4p | tr -cd 'A-Za-z0-9_.-')
	[ -n "$name" ] || leave start
	new=yes
fi
line=$(sessions | grep -F "|$name|")
agent=$(field 1) display=$(field 3) cookie=$(field 7 | tr -cd 0-9a-f) port=$(field 9 | tr -cd 0-9) sound=$(field 10 | tr -cd 0-9)
[ -n "$port" ] || leave start

here=$port
until ssh -F none -S "$ctl" -O forward -L "127.0.0.1:$here:127.0.0.1:$port" there 3>&-; do
	here=$((here + 7))
	[ $here -lt $((port + 70)) ] || leave forward
done
echo "nx/nx,retry=5,composite=1,connect=127.0.0.1,clipboard=none,cookie=$cookie,port=$here,errors=$HOME/nx.log:$display" > "$HOME/options"
show() {
	NX_CLIENT=/bin/true NX_ROOT=$HOME nxproxy -S "nx/nx,options=$HOME/options:$display" > "$HOME/nxproxy.log" 2>&1 3>&- &
	proxy=$!
}
show
if [ -n "$new" ]; then
	there "setsid x2goruncommand $display $agent $name $sound $QUOTED none D > /dev/null 2>&1 & exit" > /dev/null
fi
i=0
until grep -qs 'Session started\|Established X server' "$HOME/nxproxy.log"; do
	i=$((i + 1))
	[ $i -lt 120 ] || { tail -n 5 "$HOME/nxproxy.log"; leave start; }
	sleep 0.5
	# The tunnel is there before nxagent listens at its other end.
	if [ $i -lt 40 ] && { ! kill -0 $proxy 2> /dev/null || grep -qs '^Error:\|closed the connection' "$HOME/nxproxy.log"; }; then
		kill -KILL $proxy 2> /dev/null
		show
	fi
done
new=
say connected
wait $proxy

kill -0 $link 2> /dev/null || leave lost
i=0
while [ $i -lt 5 ]; do
	sleep 1
	list=$(there 'x2golistsessions; echo done') || leave lost
	line=$(echo "$list" | grep -F "|$name|")
	case $(field 5) in
	"" | F) say ended; exit 0 ;;
	S) leave taken ;;
	esac
	i=$((i + 1))
done
leave lost
