-- Adjust bucket levels once a request's real cost is known.
--
-- ARGV per bucket, in order: capacity, delta
-- A positive delta refunds an over-estimate; a negative one charges the
-- shortfall (the level may go below zero, which delays the next request).
for i = 1, #KEYS do
  local cap = tonumber(ARGV[i * 2 - 1])
  local delta = tonumber(ARGV[i * 2])
  local tokens = tonumber(redis.call('HGET', KEYS[i], 'tokens'))
  if tokens then
    redis.call('HSET', KEYS[i], 'tokens', tostring(math.min(cap, tokens + delta)))
  end
end
return 1
