-- 0070: drop the Logistics desk's tables now that iag-logistics-service holds
-- them (shipments, named_routes, lane_rates, record_notes, shipment_documents
-- from 0069; carriers from 0057).
--
-- Each table is dropped only when every one of its rows is already in the
-- logistics schema, matched by id: the service's migration 002 (or its
-- import-fleet command) copies them there. When the logistics schema is
-- missing or this login cannot read it, or any row has not been copied,
-- nothing is dropped and a NOTICE names the table. Data is never lost to a
-- deploy that ran too early; a later migration can finish the job.
--
-- trip_pods keeps shipment_ref: proof of delivery stays in fleet and names the
-- shipment by its reference.

DO $$
DECLARE
    t       TEXT;
    missing BIGINT;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'logistics')
       OR NOT has_schema_privilege(current_user, 'logistics', 'USAGE') THEN
        RAISE NOTICE 'fleet 0070: logistics schema missing or unreadable; nothing dropped';
        RETURN;
    END IF;
    FOREACH t IN ARRAY ARRAY['shipments', 'named_routes', 'lane_rates', 'record_notes', 'shipment_documents', 'carriers'] LOOP
        IF to_regclass(t) IS NULL THEN
            CONTINUE;
        END IF;
        IF to_regclass('logistics.' || t) IS NULL
           OR NOT has_table_privilege(current_user, 'logistics.' || t, 'SELECT') THEN
            RAISE NOTICE 'fleet 0070: logistics.% missing or unreadable; % kept', t, t;
            CONTINUE;
        END IF;
        EXECUTE format(
            'SELECT count(*) FROM %I f WHERE NOT EXISTS (SELECT 1 FROM logistics.%I l WHERE l.id = f.id)', t, t)
            INTO missing;
        IF missing > 0 THEN
            RAISE NOTICE 'fleet 0070: % row(s) of % not yet in logistics.%; % kept', missing, t, t, t;
            CONTINUE;
        END IF;
        EXECUTE format('DROP TABLE %I', t);
        RAISE NOTICE 'fleet 0070: dropped %', t;
    END LOOP;
END $$;
