# Security

## Report a vulnerability

Please don't open a public issue. Use
[Report a vulnerability](https://github.com/lnashier/glow/security/advisories/new) on GitHub, which only the maintainers can see.

Tell us what an attacker can do, and how to reproduce it. A small program helps most. We answer as soon as we can, and publish an
advisory together with the fix. If you like, it names you.

## Supported versions

Fixes go into the latest release. There are no fixes for older ones.

## What to know when you use Glow

- **Data in logs.** Glow logs your data only at the level `glow.LevelData`, and with `glow.Verbose`. Don't use these in production if
  the data is confidential.
- **Data on the disk.** `diskqueue` doesn't encrypt messages. Only the user who runs the program can read the files on Linux and macOS.
  On Windows, they have the permissions of the directory. Files of messages that are done stay for a while.
- **Data from others.** Glow doesn't limit the size of a message. If others can publish to your queue, check the size before you
  decode a message, or let the queue do it.
