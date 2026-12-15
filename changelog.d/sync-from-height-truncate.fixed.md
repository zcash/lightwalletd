`--sync-from-height` now removes the discarded blocks from the cache files.
Before, re-fetched blocks were appended after them, so the server returned
the old blocks, and the cache was treated as corrupt and rebuilt on the next
restart.
