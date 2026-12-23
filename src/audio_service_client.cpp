#include "audio_service_client.h"
#include "aico_log.h"
#include "uds_client.h"
#include <limits>
#include <stdio.h>

namespace aico {

// Extra time added to the socket timeout on top of the server-side long-poll
// timeout. Gives the server room to encode and send the response after the
// poll returns, and absorbs scheduling jitter on the embedded target.
static const uint32_t kSocketPaddingMs = 3000;

AudioServiceClient::AudioServiceClient(const char* socket_path)
    : socket_path_(socket_path ? socket_path : "") {}

static std::string session_id_field(uint64_t session_id) {
    return "\"session_id\":\"" + std::to_string(session_id) + "\"";
}

static AicoServiceStatus start_session(const std::string& socket_path, const char* op,
                                       const AudioFormat& fmt, uint64_t* session_id) {
    std::string req = audio_request_json(op, audio_format_to_json(fmt));

    UdsMessage resp;
    AicoServiceStatus transport = uds_request_once(socket_path, req, {}, &resp);
    if (transport != AicoServiceStatus::OK) return transport;

    AicoServiceStatus status = audio_response_status(resp.header_json.c_str());
    if (status == AicoServiceStatus::OK && session_id) {
        *session_id = audio_json_u64(resp.header_json.c_str(), "session_id");
    }
    return status;
}

static AicoServiceStatus stop_session(const std::string& socket_path, const char* op,
                                      uint64_t session_id) {
    std::string req = audio_request_json(op, session_id_field(session_id));
    UdsMessage resp;
    AicoServiceStatus transport = uds_request_once(socket_path, req, {}, &resp);
    if (transport != AicoServiceStatus::OK) return transport;
    return audio_response_status(resp.header_json.c_str());
}

// -----------------------------------------------------------------------
// Recording
// -----------------------------------------------------------------------

AicoServiceStatus AudioServiceClient::start_recording(const AudioFormat& fmt,
                                                     RecordStartResult* out) {
    return start_session(socket_path_, "start_recording", fmt, out ? &out->session_id : nullptr);
}

AicoServiceStatus AudioServiceClient::read_record_chunk(uint64_t session_id,
                                                          uint32_t timeout_ms,
                                                          AudioChunkResult* out) {
    std::string extra = session_id_field(session_id) + ",\"timeout_ms\":" + std::to_string(timeout_ms);
    std::string req   = audio_request_json("read_record_chunk", extra);

    // Socket timeout must exceed the server-side long-poll timeout.
    uint32_t socket_timeout_ms = timeout_ms;
    if (socket_timeout_ms > std::numeric_limits<uint32_t>::max() - kSocketPaddingMs) {
        socket_timeout_ms = std::numeric_limits<uint32_t>::max();
    } else {
        socket_timeout_ms += kSocketPaddingMs;
    }

    UdsMessage resp;
    AicoServiceStatus transport = uds_request_once(socket_path_, req, {}, &resp,
                                                     socket_timeout_ms);
    if (transport != AicoServiceStatus::OK) return transport;

    AicoServiceStatus status = audio_response_status(resp.header_json.c_str());
    if (status == AicoServiceStatus::OK && out) {
        out->pcm           = std::move(resp.payload);
        out->end_of_stream = audio_json_bool(resp.header_json.c_str(), "end_of_stream");
    }
    return status;
}

AicoServiceStatus AudioServiceClient::stop_recording(uint64_t session_id) {
    return stop_session(socket_path_, "stop_recording", session_id);
}

// -----------------------------------------------------------------------
// Playback
// -----------------------------------------------------------------------

AicoServiceStatus AudioServiceClient::start_playback(const AudioFormat& fmt,
                                                    PlaybackStartResult* out) {
    return start_session(socket_path_, "start_playback", fmt, out ? &out->session_id : nullptr);
}

AicoServiceStatus AudioServiceClient::write_play_chunk(uint64_t session_id,
                                                         const uint8_t* data,
                                                         size_t len,
                                                         bool is_final) {
    if (!data && len > 0) {
        AICO_LOG_ERROR("audio_service_client", "invalid_playback_chunk",
                        "data=null length=%zu", len);
        return AicoServiceStatus::INTERNAL_ERROR;
    }

    std::string extra = session_id_field(session_id) + ",\"is_final\":" + (is_final ? "true" : "false");
    std::string req   = audio_request_json("write_play_chunk", extra);

    std::vector<uint8_t> payload;
    if (data && len > 0) payload.assign(data, data + len);

    UdsMessage resp;
    AicoServiceStatus transport = uds_request_once(socket_path_, req, payload, &resp);
    if (transport != AicoServiceStatus::OK) return transport;
    return audio_response_status(resp.header_json.c_str());
}

AicoServiceStatus AudioServiceClient::stop_playback(uint64_t session_id) {
    return stop_session(socket_path_, "stop_playback", session_id);
}

AicoServiceStatus AudioServiceClient::set_playback_volume(uint32_t volume) {
    std::string extra = "\"volume\":" + std::to_string(volume);
    std::string req   = audio_request_json("set_playback_volume", extra);

    UdsMessage resp;
    AicoServiceStatus transport = uds_request_once(socket_path_, req, {}, &resp);
    if (transport != AicoServiceStatus::OK) return transport;
    return audio_response_status(resp.header_json.c_str());
}

AicoServiceStatus AudioServiceClient::get_playback_volume(uint32_t* out) {
    std::string req = audio_request_json("get_playback_volume");

    UdsMessage resp;
    AicoServiceStatus transport = uds_request_once(socket_path_, req, {}, &resp);
    if (transport != AicoServiceStatus::OK) return transport;

    AicoServiceStatus status = audio_response_status(resp.header_json.c_str());
    if (status == AicoServiceStatus::OK && out) {
        *out = audio_json_u32(resp.header_json.c_str(), "volume");
    }
    return status;
}

// -----------------------------------------------------------------------
// Health
// -----------------------------------------------------------------------

AicoServiceStatus AudioServiceClient::health(AudioHealthResult* out) {
    std::string req = audio_request_json("health");

    UdsMessage resp;
    AicoServiceStatus transport = uds_request_once(socket_path_, req, {}, &resp);
    if (transport != AicoServiceStatus::OK) return transport;

    AicoServiceStatus status = audio_response_status(resp.header_json.c_str());
    if (status == AicoServiceStatus::OK && out) {
        out->recording_active  = audio_json_bool(resp.header_json.c_str(), "recording_active");
        out->playback_active   = audio_json_bool(resp.header_json.c_str(), "playback_active");
        out->record_sessions   = audio_json_u32(resp.header_json.c_str(),  "record_sessions");
        out->playback_sessions = audio_json_u32(resp.header_json.c_str(),  "playback_sessions");
    }
    return status;
}

}  // namespace aico
