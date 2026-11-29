"""system.py — server-wide settings. Today: the base domain (see domain_service)."""
from fastapi import APIRouter, Depends, HTTPException

from app.auth import require_admin
from app.config import settings
from app.models.schemas import DomainChangeRequest, DomainInfoResponse, DomainJob
from app.services import domain_service

router = APIRouter()


def _info() -> DomainInfoResponse:
    d = settings.BASE_DOMAIN
    return DomainInfoResponse(base_domain=d, api_domain=f"api.{d}", ui_domain=f"ui.{d}",
                              job=domain_service.current_job())


@router.get("/domain", response_model=DomainInfoResponse,
            summary="Current base domain and the last base-domain change job")
def get_domain(_=Depends(require_admin)):
    return _info()


@router.post("/domain", response_model=DomainInfoResponse, status_code=202,
             summary="Move the server to a new base domain (background job)")
def change_domain(request: DomainChangeRequest, _=Depends(require_admin)):
    """Starts the change and returns at once; poll `GET /system/domain/status`. The job
    first issues a certificate for `api.{domain}` and aborts with nothing changed if that
    fails, so DNS for `api.{domain}` and `*.{domain}` must already point at this server.
    On success the old `api.{old}` vhost is gone: clients must switch to the new domain."""
    try:
        domain_service.start(request.domain, request.reconfigure_projects,
                             request.reassign_custom_domains)
    except ValueError as e:
        raise HTTPException(status_code=400, detail=str(e))
    except RuntimeError as e:
        raise HTTPException(status_code=409, detail=str(e))
    return _info()


@router.get("/domain/status", response_model=DomainJob,
            summary="Progress of the running (or last) base-domain change")
def domain_status(_=Depends(require_admin)):
    job = domain_service.current_job()
    if job is None:
        raise HTTPException(status_code=404, detail="no base domain change has run since the server started")
    return job
