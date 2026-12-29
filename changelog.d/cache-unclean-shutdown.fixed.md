After an unclean shutdown, lightwalletd now trims incomplete or unindexed
data from the block cache and keeps the complete indexed blocks, avoiding
an unnecessary full cache download.
