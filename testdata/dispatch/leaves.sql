-- leaves: pending_offer_can_be_declined
-- A worker can always say no.
-- by: jobs.Service.Decline
SELECT id FROM offer WHERE status = 'pending';

-- leaves: pending_offer_can_be_accepted
-- Not true: the job may have started with somebody else.
-- by: Service.Accept
SELECT id FROM offer WHERE status = 'pending';

-- leaves: started_job_moves_on
SELECT id FROM job WHERE status = 'started';

-- leaves: paid_job_moves_on
-- Not true either: nothing follows the payment.
-- by: Service.Finish
SELECT id FROM job WHERE status = 'paid';
