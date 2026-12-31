#!/bin/sh
# semaphore-server.sh <command>: runs the Semaphore server with the command
# and stops it after AI-App. On the way down AI-App
# stops its Semaphore tasks and deletes the SSH keys it registered, so
# Semaphore has to answer until AI-App has ended. The compose file does not
# tie the two together with depends_on, because AI-App also runs without
# Semaphore and would then not start when Semaphore cannot.
#
# Whether AI-App is stopping is seen from the network: Docker resolves a
# service name while its container runs, and AI-App and its neighbors close
# their port as soon as they are told to stop.

# How long nothing may change before AI-App counts as staying up, that is,
# only Semaphore is being stopped. In 1/100 seconds, as now() counts.
quiet=${STOP_QUIET:-200}
# The longest wait: 10 seconds each for the natural language agent and the
# engine, which compose stops before AI-App, then the stop_grace_period of
# AI-App. The stop_grace_period of this service has to be longer.
limit=${STOP_LIMIT:-10500}

now() {
	read -r uptime _ </proc/uptime
	echo "${uptime%.*}${uptime#*.}"
}

# state <service> <port>: up, closing (it runs, but its port refuses) or gone
state() {
	if ! timeout 2 getent hosts "$1" >/dev/null 2>&1; then
		echo gone
	elif nc -z -w 1 "$1" "$2" >/dev/null 2>&1; then
		echo up
	else
		echo closing
	fi
}

wait_for_ai_app() {
	start=$(now)
	changed=$start
	app='' nl='' engine='' openbao=''
	while kill -0 "$server" 2>/dev/null; do
		last=$app
		app=$(state ai-app-server 8090)
		[ "$app" = gone ] && return
		# Back up after closing: it was restarted.
		[ "$last" = closing ] && [ "$app" = up ] && return

		# The services compose stops or restarts before AI-App. One that is
		# gone is not looked up again.
		before="$nl $engine $openbao"
		[ "$nl" = gone ] || nl=$(state mock-partner-nl-agent 8093)
		[ "$engine" = gone ] || engine=$(state ai-automation-engine 8091)
		[ "$openbao" = gone ] || openbao=$(state openbao 8200)

		t=$(now)
		case "$app $nl $engine $openbao" in
		*closing*) changed=$t ;;
		esac
		[ "$before" = "$nl $engine $openbao" ] || changed=$t
		if [ $((t - start)) -ge "$limit" ]; then
			echo "AI-App has not stopped in time; stopping Semaphore" >&2
			return
		fi
		[ $((t - changed)) -ge "$quiet" ] && return
		sleep 0.2
	done
}

stop() {
	# Not ignored until the wait is over: the commands it runs would inherit
	# that, and timeout could not end them.
	trap : TERM INT
	wait_for_ai_app
	trap '' TERM INT
	echo "Stopping Semaphore" >&2
	kill -TERM "$server" 2>/dev/null
	wait "$server"
	exit $?
}

trap stop TERM INT
"$@" &
server=$!
wait "$server"
exit $?
