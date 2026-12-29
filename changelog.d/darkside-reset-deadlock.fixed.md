In darkside mode, `Reset` could deadlock with the block ingestor if it was
called while blocks were still being added to the cache. `Reset`, and every
later request that needs darkside's state, then hung until the server was
stopped.
