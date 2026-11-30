# Dead-letter replay policy (synthetic)

This is a synthetic, reviewer-owned policy for the banking showcase. It is recorded test data. It describes a Temporal workflow that does not exist and is not part of any real repository.

The `ReplayDeadLetter` workflow reads the dead-letter topic `movement-lifecycle-v1.dlq`. Each record is replayed by an activity with a retry policy of three attempts and exponential backoff.

Compensation: a consumer compensates a movement that has been waiting in the dead-letter topic for more than seven days. Do not replay records older than seven days. Consumers have already compensated for them, and a replay would apply the movement twice.

An activity timeout is an infrastructure failure of the workflow. It is retried by the retry policy and says nothing about this policy.
