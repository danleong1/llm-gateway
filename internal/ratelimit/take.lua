-- Atomically take tokens from several token buckets: all of them or none.
--
-- KEYS[i]   bucket key (all keys share one hash tag, so this works on Redis Cluster)
-- ARGV      per bucket, in order: capacity, refill_per_ms, cost
--
-- Buckets refill lazily: the level is recomputed from the elapsed time on each
-- call, so no background process is needed. Redis server time is used, never
-- the caller's clock, so gateway replicas with skewed clocks still agree.
--
-- Returns {1, remaining_1, ..., remaining_n} when allowed,
--         {0, retry_after_ms}                  when not.
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)

local level = {}
local wait = 0
for i = 1, #KEYS do
  local cap = tonumber(ARGV[i * 3 - 2])
  local rate = tonumber(ARGV[i * 3 - 1])
  local cost = tonumber(ARGV[i * 3])
  local h = redis.call('HMGET', KEYS[i], 'tokens', 'ts')
  local tokens = tonumber(h[1]) or cap
  local ts = tonumber(h[2]) or now
  tokens = math.min(cap, tokens + math.max(0, now - ts) * rate)
  level[i] = tokens
  if tokens < cost then
    wait = math.max(wait, math.ceil((cost - tokens) / rate))
  end
end

if wait > 0 then
  return {0, wait}
end

local out = {1}
for i = 1, #KEYS do
  local cap = tonumber(ARGV[i * 3 - 2])
  local rate = tonumber(ARGV[i * 3 - 1])
  local left = level[i] - tonumber(ARGV[i * 3])
  redis.call('HSET', KEYS[i], 'tokens', tostring(left), 'ts', tostring(now))
  -- Expire once the bucket would be full again anyway, plus slack.
  redis.call('PEXPIRE', KEYS[i], math.ceil(cap / rate) + 60000)
  out[#out + 1] = math.floor(left)
end
return out
