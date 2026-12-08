#!/bin/sh
# Rex, and not Debian's (R)?ex, which has the same name at the same path.
/usr/bin/rex version 2>/dev/null | grep -q '^api: revision '
