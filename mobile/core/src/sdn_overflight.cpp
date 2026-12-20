#include "sdn_core_internal.hpp"
#include "sds_mobile_generated.h"

#include <algorithm>
#include <cmath>
#include <cstdio>
#include <cstring>
#include <string>

namespace sdn::core {
namespace {

using namespace sdn::sds;

constexpr double kPi = 3.14159265358979323846;
constexpr double kTwoPi = 2.0 * kPi;
constexpr double kDeg2Rad = kPi / 180.0;
constexpr double kRad2Deg = 180.0 / kPi;
constexpr double kMuEarthKm3S2 = 398600.4418;
constexpr double kReEarthKm = 6378.137;
constexpr double kWgs84F = 1.0 / 298.257223563;
constexpr double kWgs84E2 = kWgs84F * (2.0 - kWgs84F);
constexpr double kJ2 = 1.08262668e-3;
constexpr double kOmegaEarthRadS = 7.2921150e-5;

struct Vec3 {
  double x, y, z;
};

inline Vec3 operator-(const Vec3 &a, const Vec3 &b) { return {a.x - b.x, a.y - b.y, a.z - b.z}; }
inline Vec3 operator*(const Vec3 &a, double s) { return {a.x * s, a.y * s, a.z * s}; }
inline double dot(const Vec3 &a, const Vec3 &b) { return a.x * b.x + a.y * b.y + a.z * b.z; }
inline Vec3 cross(const Vec3 &a, const Vec3 &b) {
  return {a.y * b.z - a.z * b.y, a.z * b.x - a.x * b.z, a.x * b.y - a.y * b.x};
}
inline double norm(const Vec3 &a) { return std::sqrt(dot(a, a)); }
inline Vec3 normalize(const Vec3 &a) {
  const double n = norm(a);
  return n > 1e-12 ? Vec3{a.x / n, a.y / n, a.z / n} : Vec3{0.0, 0.0, 0.0};
}

// Civil date (UTC) to Julian Date (Jean Meeus)
double unix_ms_to_jd(int64_t unix_ms) {
  return 2440587.5 + static_cast<double>(unix_ms) / 86400000.0;
}

bool parse_iso8601_utc_ms(const std::string &iso, int64_t &out_ms) {
  int year = 0, mon = 0, day = 0, hour = 0, min = 0;
  double sec = 0.0;
  if (std::sscanf(iso.c_str(), "%d-%d-%dT%d:%d:%lf", &year, &mon, &day, &hour, &min, &sec) < 6) {
    return false;
  }
  // Howard Hinnant civil-from-days inverse
  int y = year - (mon <= 2 ? 1 : 0);
  int era = (y >= 0 ? y : y - 399) / 400;
  int yoe = y - era * 400;
  int doy = (153 * (mon + (mon > 2 ? -3 : 9)) + 2) / 5 + day - 1;
  int doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
  int64_t days = static_cast<int64_t>(era) * 146097 + doe - 719468;
  double total_sec = static_cast<double>(days) * 86400.0 + hour * 3600.0 + min * 60.0 + sec;
  out_ms = static_cast<int64_t>(std::llround(total_sec * 1000.0));
  return true;
}

// IAU-82 Greenwich Mean Sidereal Time (radians)
double gmst_rad(double jd_ut1) {
  const double tut1 = (jd_ut1 - 2451545.0) / 36525.0;
  double gmst_sec =
      67310.54841 +
      (876600.0 * 3600.0 + 8640184.812866) * tut1 +
      0.093104 * tut1 * tut1 -
      6.2e-6 * tut1 * tut1 * tut1;
  gmst_sec = std::fmod(gmst_sec, 86400.0);
  if (gmst_sec < 0.0) gmst_sec += 86400.0;
  return (gmst_sec / 86400.0) * kTwoPi;
}

struct OrbitalElements {
  uint32_t norad_cat_id = 0;
  std::string object_name;
  int64_t epoch_unix_ms = 0;
  double a_km = 0.0;
  double e = 0.0;
  double inc_rad = 0.0;
  double raan_rad = 0.0;
  double argp_rad = 0.0;
  double m0_rad = 0.0;
  double n_rad_s = 0.0;
  double ndot_rad_s2 = 0.0;
  double mu = kMuEarthKm3S2;
};

struct SwathModel {
  bool active = false;
  scvSensorShapeKind shape = scvSensorShapeKind::CONIC;
  double outer_half_deg = 0.0;
  double inner_half_deg = 0.0;
  double x_half_deg = 0.0;
  double y_half_deg = 0.0;
  double min_range_km = 0.0;
  double max_range_km = 0.0;
  scvSarLookSide sar_side = scvSarLookSide::UNSPECIFIED;
};

bool parse_omm(const uint8_t *raw, size_t len, OrbitalElements &out) {
  const auto kind = detect_sds_frame(raw, len, "$OMM");
  if (kind == FrameKind::Invalid) return false;
  flatbuffers::Verifier v(raw, len);
  const OMM *rec = nullptr;
  if (kind == FrameKind::SizePrefixed) {
    if (!VerifySizePrefixedOMMBuffer(v)) return false;
    rec = GetSizePrefixedOMM(raw);
  } else {
    if (!VerifyOMMBuffer(v)) return false;
    rec = GetOMM(raw);
  }

  out.norad_cat_id = rec->NORAD_CAT_ID();
  out.object_name = rec->OBJECT_NAME() ? rec->OBJECT_NAME()->str() : "UNKNOWN";
  out.mu = rec->GM() > 0.0 ? rec->GM() : kMuEarthKm3S2;

  if (rec->EPOCH() && parse_iso8601_utc_ms(rec->EPOCH()->str(), out.epoch_unix_ms)) {
    // parsed ISO epoch
  } else if (rec->USER_DEFINED_EPOCH_TIMESTAMP() > 0.0) {
    out.epoch_unix_ms = static_cast<int64_t>(std::llround(rec->USER_DEFINED_EPOCH_TIMESTAMP() * 1000.0));
  } else {
    return false;
  }

  if (rec->MEAN_MOTION() > 0.0) {
    out.n_rad_s = rec->MEAN_MOTION() * kTwoPi / 86400.0;
    out.a_km = std::cbrt(out.mu / (out.n_rad_s * out.n_rad_s));
  } else if (rec->SEMI_MAJOR_AXIS() > kReEarthKm) {
    out.a_km = rec->SEMI_MAJOR_AXIS();
    out.n_rad_s = std::sqrt(out.mu / (out.a_km * out.a_km * out.a_km));
  } else {
    return false;
  }

  out.e = std::clamp(rec->ECCENTRICITY(), 0.0, 0.99);
  out.inc_rad = rec->INCLINATION() * kDeg2Rad;
  out.raan_rad = rec->RA_OF_ASC_NODE() * kDeg2Rad;
  out.argp_rad = rec->ARG_OF_PERICENTER() * kDeg2Rad;
  out.m0_rad = rec->MEAN_ANOMALY() * kDeg2Rad;
  out.ndot_rad_s2 = rec->MEAN_MOTION_DOT() * kTwoPi / (86400.0 * 86400.0);
  return true;
}

void parse_swath(const uint8_t *snr_raw, size_t snr_len, double fallback_deg, SwathModel &out) {
  out = SwathModel{};
  if (snr_raw && snr_len >= 8) {
    const auto kind = detect_sds_frame(snr_raw, snr_len, "$SNR");
    if (kind != FrameKind::Invalid) {
      flatbuffers::Verifier v(snr_raw, snr_len);
      const SNR *snr = nullptr;
      if (kind == FrameKind::SizePrefixed && VerifySizePrefixedSNRBuffer(v)) {
        snr = GetSizePrefixedSNR(snr_raw);
      } else if (kind == FrameKind::Unprefixed && VerifySNRBuffer(v)) {
        snr = GetSNR(snr_raw);
      }
      if (snr) {
        const auto *fov = snr->FIELD_OF_VIEW();
        if (fov) {
          out.active = true;
          out.shape = fov->SHAPE_KIND();
          out.outer_half_deg = fov->OUTER_HALF_ANGLE_DEG();
          out.inner_half_deg = fov->INNER_HALF_ANGLE_DEG();
          out.x_half_deg = fov->X_HALF_ANGLE_DEG();
          out.y_half_deg = fov->Y_HALF_ANGLE_DEG();
          if (out.shape == scvSensorShapeKind::SAR_ANNULAR_SECTOR) {
            if (fov->OUTER_LOOK_ANGLE_DEG() > 0.0) out.outer_half_deg = fov->OUTER_LOOK_ANGLE_DEG();
            if (fov->INNER_LOOK_ANGLE_DEG() > 0.0) out.inner_half_deg = fov->INNER_LOOK_ANGLE_DEG();
            out.sar_side = fov->SAR_LOOK_SIDE();
          }
          out.min_range_km = fov->MIN_RANGE_M() / 1000.0;
          out.max_range_km = fov->MAX_RANGE_M() / 1000.0;
          return;
        }
      }
    }
  }
  if (fallback_deg > 0.0) {
    out.active = true;
    out.shape = scvSensorShapeKind::CONIC;
    out.outer_half_deg = fallback_deg;
    out.inner_half_deg = 0.0;
  }
}

// Brouwer/Kozai J2 secular + first-order drag Keplerian propagation in TEME/ECI
void propagate_j2_eci(const OrbitalElements &el, int64_t epoch_unix_ms, Vec3 &r_eci, Vec3 &v_eci) {
  const double dt = static_cast<double>(epoch_unix_ms - el.epoch_unix_ms) / 1000.0;
  const double e = el.e;
  const double one_m_e2 = std::max(1e-6, 1.0 - e * e);
  const double p = el.a_km * one_m_e2;
  const double re_over_p = kReEarthKm / p;
  const double cos_i = std::cos(el.inc_rad);
  const double sin_i = std::sin(el.inc_rad);

  // J2 first-order secular rates (rad/s)
  const double j2_factor = 1.5 * kJ2 * re_over_p * re_over_p * el.n_rad_s;
  const double raan_dot = -j2_factor * cos_i;
  const double argp_dot = 0.5 * j2_factor * (5.0 * cos_i * cos_i - 1.0);
  const double m_dot_j2 = 0.5 * j2_factor * std::sqrt(one_m_e2) * (3.0 * cos_i * cos_i - 1.0);

  const double raan = el.raan_rad + raan_dot * dt;
  const double argp = el.argp_rad + argp_dot * dt;
  double M = el.m0_rad + (el.n_rad_s + m_dot_j2) * dt + 0.5 * el.ndot_rad_s2 * dt * dt;
  M = std::fmod(M, kTwoPi);
  if (M < 0.0) M += kTwoPi;

  // Solve Kepler's equation E - e*sin(E) = M via Newton-Raphson
  double E = M + e * std::sin(M);
  for (int iter = 0; iter < 12; ++iter) {
    const double f = E - e * std::sin(E) - M;
    const double fp = 1.0 - e * std::cos(E);
    const double dE = f / fp;
    E -= dE;
    if (std::abs(dE) < 1e-12) break;
  }

  const double cos_E = std::cos(E);
  const double sin_E = std::sin(E);
  const double sqrt_1me2 = std::sqrt(one_m_e2);
  const double r_mag = el.a_km * (1.0 - e * cos_E);

  // Perifocal position & velocity (km, km/s)
  const double x_pf = el.a_km * (cos_E - e);
  const double y_pf = el.a_km * sqrt_1me2 * sin_E;
  const double v_scale = std::sqrt(el.mu * el.a_km) / r_mag;
  const double vx_pf = -v_scale * sin_E;
  const double vy_pf = v_scale * sqrt_1me2 * cos_E;

  // Rotate PQW -> ECI
  const double cO = std::cos(raan), sO = std::sin(raan);
  const double cw = std::cos(argp), sw = std::sin(argp);
  const double r11 = cO * cw - sO * sw * cos_i;
  const double r12 = -cO * sw - sO * cw * cos_i;
  const double r21 = sO * cw + cO * sw * cos_i;
  const double r22 = -sO * sw + cO * cw * cos_i;
  const double r31 = sw * sin_i;
  const double r32 = cw * sin_i;

  r_eci = {r11 * x_pf + r12 * y_pf, r21 * x_pf + r22 * y_pf, r31 * x_pf + r32 * y_pf};
  v_eci = {r11 * vx_pf + r12 * vy_pf, r21 * vx_pf + r22 * vy_pf, r31 * vx_pf + r32 * vy_pf};
}

void eci_to_ecef(const Vec3 &r_eci, const Vec3 &v_eci, int64_t epoch_unix_ms, Vec3 &r_ecef, Vec3 &v_ecef) {
  const double theta = gmst_rad(unix_ms_to_jd(epoch_unix_ms));
  const double ct = std::cos(theta), st = std::sin(theta);
  r_ecef = {ct * r_eci.x + st * r_eci.y, -st * r_eci.x + ct * r_eci.y, r_eci.z};
  Vec3 v_rot = {ct * v_eci.x + st * v_eci.y, -st * v_eci.x + ct * v_eci.y, v_eci.z};
  // v_ecef = R * v_eci - omega_E x r_ecef
  v_ecef = {
      v_rot.x + kOmegaEarthRadS * r_ecef.y,
      v_rot.y - kOmegaEarthRadS * r_ecef.x,
      v_rot.z};
}

Vec3 observer_ecef_km(const sdn_observer_t &obs) {
  const double lat = obs.lat_deg * kDeg2Rad;
  const double lon = obs.lon_deg * kDeg2Rad;
  const double sin_lat = std::sin(lat), cos_lat = std::cos(lat);
  const double N = kReEarthKm / std::sqrt(1.0 - kWgs84E2 * sin_lat * sin_lat);
  const double alt_km = obs.alt_m / 1000.0;
  return {
      (N + alt_km) * cos_lat * std::cos(lon),
      (N + alt_km) * cos_lat * std::sin(lon),
      (N * (1.0 - kWgs84E2) + alt_km) * sin_lat};
}

void eval_look(
    const OrbitalElements &el,
    const SwathModel &swath,
    const sdn_observer_t &obs,
    const Vec3 &r_obs,
    int64_t epoch_unix_ms,
    sdn_look_angles_t &out) {
  Vec3 r_eci{}, v_eci{}, r_ecef{}, v_ecef{};
  propagate_j2_eci(el, epoch_unix_ms, r_eci, v_eci);
  eci_to_ecef(r_eci, v_eci, epoch_unix_ms, r_ecef, v_ecef);

  // Sub-satellite geodetic approximation
  const double r_xy = std::hypot(r_ecef.x, r_ecef.y);
  out.sat_lon_deg = std::atan2(r_ecef.y, r_ecef.x) * kRad2Deg;
  out.sat_lat_deg = std::atan2(r_ecef.z, r_xy * (1.0 - kWgs84E2)) * kRad2Deg;
  out.sat_alt_km = norm(r_ecef) - kReEarthKm;

  const Vec3 rho = r_ecef - r_obs;
  const double range = norm(rho);
  out.slant_range_km = range;
  out.range_rate_km_s = range > 1e-9 ? dot(rho, v_ecef) / range : 0.0;

  const double lat = obs.lat_deg * kDeg2Rad;
  const double lon = obs.lon_deg * kDeg2Rad;
  const double sl = std::sin(lat), cl = std::cos(lat);
  const double so = std::sin(lon), co = std::cos(lon);

  const Vec3 e_hat = {-so, co, 0.0};
  const Vec3 n_hat = {-sl * co, -sl * so, cl};
  const Vec3 u_hat = {cl * co, cl * so, sl};

  const double e_comp = dot(rho, e_hat);
  const double n_comp = dot(rho, n_hat);
  const double u_comp = dot(rho, u_hat);

  double az = std::atan2(e_comp, n_comp) * kRad2Deg;
  if (az < 0.0) az += 360.0;
  const double horiz = std::hypot(e_comp, n_comp);
  const double el_deg = std::atan2(u_comp, horiz) * kRad2Deg;

  out.azimuth_deg = az;
  out.elevation_deg = el_deg;
  out.visible = el_deg >= obs.min_elevation_deg;

  // Off-nadir angle & sensor swath intersection in spacecraft LVLH frame
  const Vec3 z_nadir = normalize(r_ecef * -1.0);
  const Vec3 los_sat_to_obs = r_obs - r_ecef;
  const Vec3 los_unit = normalize(los_sat_to_obs);
  const double cos_off = std::clamp(dot(los_unit, z_nadir), -1.0, 1.0);
  const double off_nadir_deg = std::acos(cos_off) * kRad2Deg;
  out.off_nadir_deg = off_nadir_deg;

  bool in_swath = false;
  if (out.visible && swath.active) {
    bool range_ok = true;
    if (swath.min_range_km > 0.0 && range < swath.min_range_km) range_ok = false;
    if (swath.max_range_km > 0.0 && range > swath.max_range_km) range_ok = false;

    if (range_ok) {
      if (swath.shape == scvSensorShapeKind::CONIC) {
        in_swath = (off_nadir_deg >= swath.inner_half_deg && off_nadir_deg <= swath.outer_half_deg);
      } else {
        // Build LVLH basis (x_along, y_right, z_nadir)
        const Vec3 v_proj = v_ecef - z_nadir * dot(v_ecef, z_nadir);
        const Vec3 x_along = normalize(v_proj);
        const Vec3 y_right = normalize(cross(z_nadir, x_along));
        const double lx = dot(los_unit, x_along);
        const double ly = dot(los_unit, y_right);
        const double lz = dot(los_unit, z_nadir);
        if (lz > 0.0) {
          if (swath.shape == scvSensorShapeKind::RECTANGULAR) {
            const double ax = std::abs(std::atan2(lx, lz)) * kRad2Deg;
            const double ay = std::abs(std::atan2(ly, lz)) * kRad2Deg;
            in_swath = (ax <= swath.x_half_deg && ay <= swath.y_half_deg);
          } else if (swath.shape == scvSensorShapeKind::SAR_ANNULAR_SECTOR) {
            const bool look_ok = (off_nadir_deg >= swath.inner_half_deg && off_nadir_deg <= swath.outer_half_deg);
            bool side_ok = true;
            if (swath.sar_side == scvSarLookSide::RIGHT) side_ok = (ly >= 0.0);
            else if (swath.sar_side == scvSarLookSide::LEFT) side_ok = (ly <= 0.0);
            in_swath = look_ok && side_ok;
          }
        }
      }
    }
  }
  out.in_sensor_swath = in_swath;
}

// Binary bisection to find rising/setting elevation crossing to < 250 ms accuracy
int64_t bisect_elevation(
    const OrbitalElements &el,
    const SwathModel &swath,
    const sdn_observer_t &obs,
    const Vec3 &r_obs,
    int64_t t_lo,
    int64_t t_hi,
    bool rising) {
  for (int i = 0; i < 16 && (t_hi - t_lo) > 250; ++i) {
    const int64_t mid = t_lo + (t_hi - t_lo) / 2;
    sdn_look_angles_t lk{};
    eval_look(el, swath, obs, r_obs, mid, lk);
    const bool above = lk.elevation_deg >= obs.min_elevation_deg;
    if (rising) {
      if (above) t_hi = mid;
      else t_lo = mid;
    } else {
      if (above) t_lo = mid;
      else t_hi = mid;
    }
  }
  return rising ? t_hi : t_lo;
}

}  // namespace
}  // namespace sdn::core

extern "C" {

sdn_status_t sdn_overflight_look_angles(
    const uint8_t *omm_frame,
    size_t omm_len,
    const uint8_t *snr_frame,
    size_t snr_len,
    double fallback_swath_half_angle_deg,
    const sdn_observer_t *observer,
    int64_t epoch_unix_ms,
    sdn_look_angles_t *out_angles) {
  if (!omm_frame || !observer || !out_angles) return SDN_ERR_INVALID_ARG;
  sdn::core::OrbitalElements el{};
  if (!sdn::core::parse_omm(omm_frame, omm_len, el)) return SDN_ERR_MALFORMED_BUFFER;
  sdn::core::SwathModel swath{};
  sdn::core::parse_swath(snr_frame, snr_len, fallback_swath_half_angle_deg, swath);
  const auto r_obs = sdn::core::observer_ecef_km(*observer);
  sdn::core::eval_look(el, swath, *observer, r_obs, epoch_unix_ms, *out_angles);
  return SDN_OK;
}

sdn_status_t sdn_overflight_predict(
    const uint8_t *omm_frame,
    size_t omm_len,
    const uint8_t *snr_frame,
    size_t snr_len,
    double fallback_swath_half_angle_deg,
    const sdn_observer_t *observer,
    int64_t start_unix_ms,
    double horizon_seconds,
    sdn_overflight_pass_t *out_passes,
    size_t max_passes,
    size_t *out_count) {
  if (!omm_frame || !observer || !out_passes || !out_count || horizon_seconds <= 0.0) {
    return SDN_ERR_INVALID_ARG;
  }
  *out_count = 0;

  sdn::core::OrbitalElements el{};
  if (!sdn::core::parse_omm(omm_frame, omm_len, el)) return SDN_ERR_MALFORMED_BUFFER;
  sdn::core::SwathModel swath{};
  sdn::core::parse_swath(snr_frame, snr_len, fallback_swath_half_angle_deg, swath);
  const auto r_obs = sdn::core::observer_ecef_km(*observer);

  const int64_t end_ms = start_unix_ms + static_cast<int64_t>(horizon_seconds * 1000.0);
  const int64_t coarse_step_ms = 20000;  // 20 s coarse grid

  sdn_look_angles_t prev{};
  sdn::core::eval_look(el, swath, *observer, r_obs, start_unix_ms, prev);
  bool in_pass = prev.visible;
  int64_t pass_aos = in_pass ? start_unix_ms : 0;

  for (int64_t t = start_unix_ms + coarse_step_ms; t <= end_ms && *out_count < max_passes; t += coarse_step_ms) {
    sdn_look_angles_t cur{};
    sdn::core::eval_look(el, swath, *observer, r_obs, t, cur);

    if (!in_pass && cur.visible) {
      in_pass = true;
      pass_aos = sdn::core::bisect_elevation(el, swath, *observer, r_obs, t - coarse_step_ms, t, true);
    } else if (in_pass && (!cur.visible || t + coarse_step_ms > end_ms)) {
      const int64_t pass_los = !cur.visible
                                   ? sdn::core::bisect_elevation(el, swath, *observer, r_obs, t - coarse_step_ms, t, false)
                                   : t;
      in_pass = false;

      // Refine TCA and swath interval across [pass_aos, pass_los] at 2 s resolution + golden-section refinement
      sdn_overflight_pass_t p{};
      p.norad_cat_id = el.norad_cat_id;
      sdn::core::copy_cstr(p.object_name, sizeof(p.object_name), el.object_name);
      p.aos_unix_ms = pass_aos;
      p.los_unix_ms = pass_los;
      p.max_elevation_deg = -90.0;
      p.min_slant_range_km = 1e9;
      p.min_off_nadir_deg = 180.0;

      sdn_look_angles_t lk_aos{}, lk_los{};
      sdn::core::eval_look(el, swath, *observer, r_obs, pass_aos, lk_aos);
      sdn::core::eval_look(el, swath, *observer, r_obs, pass_los, lk_los);
      p.aos_azimuth_deg = lk_aos.azimuth_deg;
      p.los_azimuth_deg = lk_los.azimuth_deg;

      const int64_t fine_step = std::max<int64_t>(1000, (pass_los - pass_aos) / 120);
      int64_t best_t = pass_aos;
      for (int64_t s = pass_aos; s <= pass_los; s += fine_step) {
        sdn_look_angles_t lk{};
        sdn::core::eval_look(el, swath, *observer, r_obs, s, lk);
        if (lk.elevation_deg > p.max_elevation_deg) {
          p.max_elevation_deg = lk.elevation_deg;
          p.tca_azimuth_deg = lk.azimuth_deg;
          p.min_slant_range_km = lk.slant_range_km;
          best_t = s;
        }
        if (lk.off_nadir_deg < p.min_off_nadir_deg) {
          p.min_off_nadir_deg = lk.off_nadir_deg;
        }
        if (lk.in_sensor_swath) {
          if (!p.swath_hit) {
            p.swath_hit = true;
            p.swath_aos_unix_ms = s;
          }
          p.swath_los_unix_ms = s;
        }
      }

      // Golden-section polish around best_t for exact TCA
      int64_t a = std::max(pass_aos, best_t - fine_step);
      int64_t b = std::min(pass_los, best_t + fine_step);
      for (int i = 0; i < 16 && (b - a) > 250; ++i) {
        const int64_t m1 = a + (b - a) / 3;
        const int64_t m2 = b - (b - a) / 3;
        sdn_look_angles_t l1{}, l2{};
        sdn::core::eval_look(el, swath, *observer, r_obs, m1, l1);
        sdn::core::eval_look(el, swath, *observer, r_obs, m2, l2);
        if (l1.elevation_deg < l2.elevation_deg) a = m1;
        else b = m2;
      }
      p.tca_unix_ms = a + (b - a) / 2;
      sdn_look_angles_t lk_tca{};
      sdn::core::eval_look(el, swath, *observer, r_obs, p.tca_unix_ms, lk_tca);
      p.max_elevation_deg = lk_tca.elevation_deg;
      p.tca_azimuth_deg = lk_tca.azimuth_deg;
      p.min_slant_range_km = lk_tca.slant_range_km;
      if (lk_tca.off_nadir_deg < p.min_off_nadir_deg) p.min_off_nadir_deg = lk_tca.off_nadir_deg;
      if (lk_tca.in_sensor_swath && !p.swath_hit) {
        p.swath_hit = true;
        p.swath_aos_unix_ms = p.tca_unix_ms;
        p.swath_los_unix_ms = p.tca_unix_ms;
      }

      if (p.los_unix_ms > p.aos_unix_ms && p.max_elevation_deg >= observer->min_elevation_deg) {
        out_passes[(*out_count)++] = p;
      }
    }
    prev = cur;
  }

  return SDN_OK;
}

}  // extern "C"
