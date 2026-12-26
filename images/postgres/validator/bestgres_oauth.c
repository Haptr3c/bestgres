/*
 * OAuth validator for PostgreSQL.
 *
 * It hands the token to the Bestgres controller in the same pod, which checks
 * it and knows which identity may use which role. So the database server needs
 * no HTTP client, no JSON parser for tokens and no cryptography for this.
 *
 * Protocol, see go/oauth/server.go: the request is the role and the token,
 * each followed by a zero byte. The answer is "+" or "-", then the identity
 * and the reason, each followed by a zero byte. Everything else is a failure.
 */
#include "postgres.h"

#include <errno.h>
#include <poll.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <sys/un.h>
#include <unistd.h>

#include "fmgr.h"
#include "libpq/oauth.h"
#include "miscadmin.h"
#include "utils/timestamp.h"

PG_MODULE_MAGIC;

#define SOCKET_PATH DEFAULT_PGSOCKET_DIR "/.bestgres-oauth"
#define TIMEOUT_MS 10000
#define MAX_ANSWER 8192

/* Waits until the socket is ready. Returns false after the deadline. */
static bool
wait_for_socket(int fd, short events, TimestampTz deadline)
{
	for (;;)
	{
		struct pollfd entry = {.fd = fd, .events = events};
		long		left = TimestampDifferenceMilliseconds(GetCurrentTimestamp(), deadline);
		int			ready;

		CHECK_FOR_INTERRUPTS();
		if (left <= 0)
		{
			errno = ETIMEDOUT;
			return false;
		}
		/* Short, so that a shutdown does not have to wait */
		ready = poll(&entry, 1, (int) Min(left, 500));
		if (ready > 0)
			return true;
		if (ready < 0 && errno != EINTR)
			return false;
	}
}

static bool
send_all(int fd, const char *data, size_t length, TimestampTz deadline)
{
	while (length > 0)
	{
		ssize_t		sent = send(fd, data, length, MSG_NOSIGNAL | MSG_DONTWAIT);

		if (sent >= 0)
		{
			data += sent;
			length -= sent;
		}
		else if (errno == EAGAIN || errno == EWOULDBLOCK)
		{
			if (!wait_for_socket(fd, POLLOUT, deadline))
				return false;
		}
		else if (errno != EINTR)
			return false;
	}
	return true;
}

/* Reads until the other side closes. Returns the length, or -1. */
static ssize_t
receive_all(int fd, char *buffer, size_t size, TimestampTz deadline)
{
	size_t		length = 0;

	for (;;)
	{
		ssize_t		received;

		if (!wait_for_socket(fd, POLLIN, deadline))
			return -1;
		if (length == size)
		{
			errno = EMSGSIZE;
			return -1;
		}
		received = recv(fd, buffer + length, size - length, MSG_DONTWAIT);
		if (received == 0)
			return length;
		if (received > 0)
			length += received;
		else if (errno != EINTR && errno != EAGAIN && errno != EWOULDBLOCK)
			return -1;
	}
}

static ssize_t
ask_controller(int fd, const char *role, const char *token, char *answer, size_t size)
{
	struct sockaddr_un address = {.sun_family = AF_UNIX};
	TimestampTz deadline = TimestampTzPlusMilliseconds(GetCurrentTimestamp(), TIMEOUT_MS);

	struct timeval timeout = {.tv_sec = TIMEOUT_MS / 1000};

	/* connect() waits while the controller has too many requests */
	(void) setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &timeout, sizeof(timeout));
	strlcpy(address.sun_path, SOCKET_PATH, sizeof(address.sun_path));
	if (connect(fd, (struct sockaddr *) &address, sizeof(address)) != 0 ||
		!send_all(fd, role, strlen(role) + 1, deadline) ||
		!send_all(fd, token, strlen(token) + 1, deadline))
		return -1;
	return receive_all(fd, answer, size, deadline);
}

static bool
validate(const ValidatorModuleState *state, const char *token, const char *role,
		 ValidatorModuleResult *result)
{
	char	   *answer = palloc(MAX_ANSWER);
	char	   *identity;
	char	   *reason;
	char	   *end;
	ssize_t		length = -1;
	int			saved_errno = 0;
	int			fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);

	result->authorized = false;

	/* On an ERROR, the backend ends, because nobody has logged in yet. That closes the socket. */
	if (fd >= 0)
		length = ask_controller(fd, role, token, answer, MAX_ANSWER);
	saved_errno = errno;
	if (fd >= 0)
		close(fd);
	if (length < 0)
	{
		errno = saved_errno;
		ereport(LOG, errmsg("could not ask the Bestgres controller about an OAuth token: %m"));
		return false;
	}

	/* Exactly "+identity\0reason\0" */
	end = answer + length;
	identity = answer + 1;
	reason = length > 1 ? memchr(identity, '\0', end - identity) : NULL;
	if (reason)
		reason++;
	if (!reason || memchr(reason, '\0', end - reason) != end - 1 ||
		(answer[0] != '+' && answer[0] != '-'))
	{
		ereport(LOG, errmsg("the Bestgres controller gave no valid answer about an OAuth token"));
		return false;
	}

	/* The identity is logged and becomes SYSTEM_USER */
	if (identity[0] != '\0')
		result->authn_id = pstrdup(identity);

	if (answer[0] == '+' && identity[0] != '\0')
		result->authorized = true;
	else
	{
#if PG_VERSION_NUM >= 190000
		result->error_detail = pstrdup(reason);
#else
		ereport(LOG, errmsg("OAuth token for user \"%s\" refused: %s", role, reason));
#endif
	}
	return true;
}

static const OAuthValidatorCallbacks callbacks = {
	PG_OAUTH_VALIDATOR_MAGIC,
	.validate_cb = validate
};

const OAuthValidatorCallbacks *
_PG_oauth_validator_module_init(void)
{
	return &callbacks;
}
