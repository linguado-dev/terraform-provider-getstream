# A 1:1 call type for free users: 10-minute cap, shorter missed-call timeout,
# speakerphone by default. Only the keys set here are managed; everything else
# keeps GetStream's defaults.
resource "getstream_video_call_type" "free" {
  name = "normal-users"
  settings = jsonencode({
    limits = { max_duration_seconds = 600 }
    ring   = { missed_call_timeout_ms = 15000 }
    audio  = { default_device = "speaker", speaker_default_on = true }
  })
}

# Import an existing call type by its name:
#   terraform import getstream_video_call_type.free normal-users
