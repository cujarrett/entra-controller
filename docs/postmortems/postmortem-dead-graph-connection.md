# Postmortem: Slow Recovery After a Router Update

On 2027-01-01 a planned router update cut the internet for about four minutes. The controller should
have recovered within a minute or two. It took another 14, because its calls to Microsoft Graph kept
timing out.

## Impact

- Every `EntraApp`, `EntraAppRole` and `EntraGrant` showed `Ready=False` for part of that time.
- Changes to apps, roles and grants waited. Nothing in Entra was changed or removed.
- Two `PlatformManagedResourceNotReady` alerts fired.

## Timeline (UTC)

- 00:03: the router update cuts the internet, and the first Graph call times out.
- 00:07: internet checks pass again. Graph calls from the controller still time out.
- 00:18: the alerts fire, after 15 minutes of `Ready=False`.
- 00:20: the first resource recovers, with no restart.
- 00:22: every resource is `Ready`.

## Why recovery was slow

Go sends every Graph call over one shared HTTP/2 connection. By default it never checks that the
connection still works. A call that times out leaves the connection open, so the next call uses it
too. That lasts until the operating system gives up on the connection.

The logs fit this, and a local test showed the same failure. The live connection was not inspected.

The wait between retries also doubled after each failure, which spread the recovery over two minutes.

## Detection

`PlatformManagedResourceNotReady` fired 11 minutes after the internet returned.

## Actions

- [x] The Graph client pings a connection that has been quiet for 10 seconds, and closes it when no
      answer comes within 15. In a local test with a dead connection, the old client still failed
      after 60 seconds. The new one recovered after 25.
- [x] The wait between retries keeps its default. It starts tiny and doubles, so the last wait is
      about as long as the outage at most. Apps that are already set up keep working meanwhile.
