# frozen_string_literal: true

# One instance of the profiled application for TestProfileTimestamps.
#
# Prints the wall clock around the start of collection. The Go test starts
# several instances and owns all assertions.

require "pyroscope"

$stdout.sync = true

def unix_nanos
  Process.clock_gettime(Process::CLOCK_REALTIME, :nanosecond)
end

def burn
  deadline = Process.clock_gettime(Process::CLOCK_MONOTONIC) + 0.01
  nil while Process.clock_gettime(Process::CLOCK_MONOTONIC) < deadline
end

# The instances differ only in the name of the busy method, so each profile in
# the merged query result can be traced to its instance.
def timestamps_workload_a
  burn
end

def timestamps_workload_b
  burn
end

before = unix_nanos
started = Pyroscope.configure do |config|
  config.application_name = ENV.fetch("PYROSCOPE_TEST_SERVICE")
  config.server_address = ENV.fetch("PYROSCOPE_TEST_URL")
end
raise "profiler did not start" unless started

puts "collecting #{before} #{unix_nanos}"

workload = method("timestamps_workload_#{ENV.fetch("WORKLOAD")}")
deadline = Process.clock_gettime(Process::CLOCK_MONOTONIC) + ENV.fetch("RUN_FOR_MS").to_i / 1000.0
while Process.clock_gettime(Process::CLOCK_MONOTONIC) < deadline
  workload.call
  sleep 0.01
end

Pyroscope.shutdown
# shutdown returns before the last profile is uploaded.
sleep 2
