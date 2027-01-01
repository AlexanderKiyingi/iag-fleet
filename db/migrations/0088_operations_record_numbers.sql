-- 0088: six more records get their number from the service when the client sends
-- none: weighbridge tickets, vehicle diagnostics, fuel card reconciliations,
-- emissions entries, route ETAs and proofs of delivery.
--
-- The apps used to make these up from their own copy of the list, so two people
-- adding a record at the same time got the same number.
--
-- Unlike 0071 a number the client does send is kept: these columns were typed or
-- app-made until now, a weighbridge ticket can carry the printed ticket's
-- number, and the apps go on sending theirs until they are updated. An update
-- that leaves the number out keeps the stored one. Rows saved before this with
-- no number stay as they are.
--
-- Additive only and re-runnable. Never edit this file once applied; add a new one.

CREATE OR REPLACE FUNCTION fleet_reference_if_blank() RETURNS trigger AS $$
BEGIN
    IF btrim(COALESCE(NEW.reference, '')) = '' THEN
        IF TG_OP = 'UPDATE' THEN
            NEW.reference := OLD.reference;
        ELSE
            -- TG_ARGV: series, prefix.
            NEW.reference := fleet_next_document_number(TG_ARGV[0], TG_ARGV[1]);
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS weighbridge_tickets_reference ON weighbridge_tickets;
CREATE TRIGGER weighbridge_tickets_reference
    BEFORE INSERT OR UPDATE ON weighbridge_tickets
    FOR EACH ROW EXECUTE FUNCTION fleet_reference_if_blank('weighbridge_ticket', 'WGH');

DROP TRIGGER IF EXISTS vehicle_diagnostics_reference ON vehicle_diagnostics;
CREATE TRIGGER vehicle_diagnostics_reference
    BEFORE INSERT OR UPDATE ON vehicle_diagnostics
    FOR EACH ROW EXECUTE FUNCTION fleet_reference_if_blank('vehicle_diagnostic', 'DTC');

DROP TRIGGER IF EXISTS fuel_card_reconciliations_reference ON fuel_card_reconciliations;
CREATE TRIGGER fuel_card_reconciliations_reference
    BEFORE INSERT OR UPDATE ON fuel_card_reconciliations
    FOR EACH ROW EXECUTE FUNCTION fleet_reference_if_blank('fuel_card_reconciliation', 'CARD');

DROP TRIGGER IF EXISTS emissions_entries_reference ON emissions_entries;
CREATE TRIGGER emissions_entries_reference
    BEFORE INSERT OR UPDATE ON emissions_entries
    FOR EACH ROW EXECUTE FUNCTION fleet_reference_if_blank('emissions_entry', 'CO2');

DROP TRIGGER IF EXISTS route_etas_reference ON route_etas;
CREATE TRIGGER route_etas_reference
    BEFORE INSERT OR UPDATE ON route_etas
    FOR EACH ROW EXECUTE FUNCTION fleet_reference_if_blank('route_eta', 'ETA');

DROP TRIGGER IF EXISTS trip_pods_reference ON trip_pods;
CREATE TRIGGER trip_pods_reference
    BEFORE INSERT OR UPDATE ON trip_pods
    FOR EACH ROW EXECUTE FUNCTION fleet_reference_if_blank('trip_pod', 'POD');
