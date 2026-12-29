package writegate

// Process is the Gate of this process. It is on the config of the management cluster (main) and on the config of
// every other cluster (clusterkube), so one Shut stops the changes to all of them.
var Process = New()
