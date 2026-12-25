package fuel

// Exported readings of the anomaly thresholds, so IAG Admin's settings report
// shows the same values the checks use.

func TankOverflowRatio() float64        { return tankOverflowRatio() }
func TelemetryLitresTolerance() float64 { return telemetryLitresTolerance() }
func EfficiencyLowRatio() float64       { return efficiencyLowRatio() }
func EfficiencyHighRatio() float64      { return efficiencyHighRatio() }
func EfficiencyMinSamples() int         { return efficiencyMinSamples() }
func EfficiencyMaxSamples() int         { return efficiencyMaxSamples() }
