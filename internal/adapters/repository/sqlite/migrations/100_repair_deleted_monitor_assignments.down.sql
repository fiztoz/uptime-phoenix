-- The removed rows belonged to deleted monitors. An older binary has the same
-- cascade rules, so recreating those dangling assignments would break refresh.
SELECT 1;
